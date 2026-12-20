package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// ---- 结构化刷机 dry-run 计划（真刷未开放）----
//
// POST /phone/flash/plan 只做计划回显与前置校验：目标序列号/机型/
// 版本/槽位、每步分区与镜像、备份覆盖、单设备与电量。明确不执行
// 任何 fastboot 命令、不消费 danger 确认（danger_wired=false、
// flash_execution_wired=false、executable=false）。将来真刷接口
// 必须另行实现并消费客户确认，不能把本计划当授权。
//
// 请求（JSON）：
//	{"serial":"...","device":"...",
//	 "steps":[{"partition":"boot","image_name":"patched-boot.img",
//	            "image_sha256":"<64hex>"}]}
// 兼容简写 "partitions":["boot","init_boot"]（无镜像信息）。
// serial/device 可省略，传了必须与 detect/备份绑定一致。
// 任一前置不满足（无有效备份绑定、绑定哈希复检失败、detect 字段
// 缺失或与绑定不一致、单设备枚举超时/解析失败、电量不足、分区
// 未知/重复/槽位对不上、必需备份未覆盖该分区当前槽）一律拒绝
// 生成计划（fail closed），不回半份计划。

type flashPlanStepReq struct {
	Partition string `json:"partition"`
	ImageName string `json:"image_name"`
	ImageSHA  string `json:"image_sha256"`
}

type flashPlanReq struct {
	Serial     string             `json:"serial"`
	Device     string             `json:"device"`
	Steps      []flashPlanStepReq `json:"steps"`
	Partitions []string           `json:"partitions"`
}

// flashPlanTTL 与 danger 确认 TTL 统一 5 分钟：计划过期须重新生成。
const flashPlanTTL = 5 * time.Minute

func handleFlashPlan(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed: POST a dry-run plan request", http.StatusMethodNotAllowed)
		return
	}
	var req flashPlanReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request: invalid json body", http.StatusBadRequest)
		return
	}
	if !guardRemote(w, "生成刷机 dry-run 计划（不执行）") {
		return
	}
	defer beginRemoteOp()()
	phoneStateMu.Lock()
	defer phoneStateMu.Unlock()

	fail := func(msg string) {
		writeJSON(w, map[string]any{
			"ok": false, "dry_run": true, "executable": false,
			"danger_wired": false, "flash_execution_wired": false,
			"error": msg,
			"note":  "dry-run 计划未生成：真刷未开放，本接口不执行任何刷机命令",
		})
	}

	steps := req.Steps
	for _, p := range req.Partitions {
		steps = append(steps, flashPlanStepReq{Partition: p})
	}
	if len(steps) == 0 {
		fail("steps/partitions required: name each partition to plan")
		return
	}
	if len(steps) > len(knownBackupPartitions)*2 {
		fail("too many steps")
		return
	}

	snap := getDetectSnapshot()
	if err := detectBindingError(snap); err != nil {
		fail("detect incomplete: " + err.Error())
		return
	}
	if err := detectFreshError(snap); err != nil {
		fail(err.Error())
		return
	}
	if err := batteryGateError(snap); err != nil {
		fail(err.Error())
		return
	}
	bind := getBackupBinding()
	if bind == nil || time.Since(bind.VerifiedAt) >= 2*time.Hour {
		fail("no valid backup binding: run /phone/detect and /phone/backup/verify first")
		return
	}
	if bind.Serial != snap.Serial || !strings.EqualFold(bind.Device, snap.Device) ||
		bind.Fingerprint != snap.Fingerprint || bind.Model != snap.Model ||
		bind.Slot != snap.Slot || (bind.Version != "" && bind.Version != snap.Version) {
		fail("backup binding does not match detected phone (serial/device/model/fingerprint/slot): re-run detect and backup verify")
		return
	}
	if s := strings.TrimSpace(req.Serial); s != "" && s != snap.Serial {
		fail(fmt.Sprintf("requested serial %s does not match detected %s", s, snap.Serial))
		return
	}
	if d := strings.TrimSpace(req.Device); d != "" && !strings.EqualFold(d, snap.Device) {
		fail(fmt.Sprintf("requested device %s does not match detected %s", d, snap.Device))
		return
	}

	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	// 单设备复核：枚举超时/解析失败同样拒绝生成计划（不等于 0 台）。
	mode, err := checkSingleDevice(rctx, snap.Serial, true)
	if err != nil {
		fail("single device check failed: " + err.Error())
		return
	}
	// 备份哈希复检：校验后文件被换/副本损坏/符号链接逃逸都不生成计划。
	if !recheckBackupBindingHashes(rctx) {
		fail("backup binding hash recheck failed: re-run /phone/backup/verify")
		return
	}
	manifest, exists, err := loadBackupManifest(bind.Dir)
	if err != nil || !exists {
		fail("backup manifest unreadable: re-run /phone/backup/verify")
		return
	}

	type planStep struct {
		Order             int      `json:"order"`
		Partition         string   `json:"partition"`
		ResolvedPartition string   `json:"resolved_partition"`
		ImageName         string   `json:"image_name,omitempty"`
		ImageSHA256       string   `json:"image_sha256,omitempty"`
		BackupPartition   string   `json:"backup_partition"`
		BackupFile        string   `json:"backup_file"`
		BackupSHA256      string   `json:"backup_sha256"`
		Action            string   `json:"action"`
		WouldRunArgv      []string `json:"would_run_argv_not_executed"`
	}
	seen := map[string]bool{}
	planSteps := []planStep{}
	for i, st := range steps {
		part := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(st.Partition)), ".img")
		base := partitionBase(part)
		if !knownBackupPartitions[base] ||
			(part != base && part != base+"_a" && part != base+"_b") {
			fail(fmt.Sprintf("unknown partition %q", st.Partition))
			return
		}
		// 解析目标槽：无槽位名在 A/B 机型上落到当前槽；显式另一槽
		// 拒绝（计划不能把镜像刷到非当前槽）；非 A/B 带槽位拒绝。
		resolved := part
		switch {
		case snap.Slot == "none" && part != base:
			fail(fmt.Sprintf("partition %q is slotted but device is not A/B", part))
			return
		case (snap.Slot == "a" || snap.Slot == "b") && part == base:
			resolved = base + "_" + snap.Slot
		case (snap.Slot == "a" || snap.Slot == "b") && part != base+"_"+snap.Slot:
			fail(fmt.Sprintf("partition %q is not current slot %q", part, snap.Slot))
			return
		}
		if seen[resolved] {
			fail(fmt.Sprintf("duplicate partition %q", resolved))
			return
		}
		seen[resolved] = true
		imageName := strings.TrimSpace(st.ImageName)
		if imageName != "" && (imageName != filepath.Base(imageName) ||
			strings.ContainsAny(imageName, "\r\n") || len([]rune(imageName)) > 200) {
			fail(fmt.Sprintf("bad image_name %q: basename only", st.ImageName))
			return
		}
		imageSHA := strings.ToLower(strings.TrimSpace(st.ImageSHA))
		if imageSHA != "" && !planSHARe.MatchString(imageSHA) {
			fail("image_sha256 must be 64 hex")
			return
		}
		// 备份覆盖：该分区必须有当前槽（或无槽位）原厂备份可救援，
		// 只有另一槽备份不算覆盖。
		backupName := ""
		for _, cand := range []string{resolved, base} {
			if _, ok := manifest.Partitions[cand]; ok {
				if _, inBind := bind.Hashes[cand]; inBind {
					backupName = cand
					break
				}
			}
		}
		if backupName == "" {
			fail(fmt.Sprintf("no verified backup covers partition %q (slot %q): verify backup first", resolved, snap.Slot))
			return
		}
		mp := manifest.Partitions[backupName]
		argvImage := imageName
		if argvImage == "" {
			argvImage = "<patched-" + base + ".img>"
		}
		planSteps = append(planSteps, planStep{
			Order: i + 1, Partition: part, ResolvedPartition: resolved,
			ImageName: imageName, ImageSHA256: imageSHA,
			BackupPartition: backupName, BackupFile: mp.File,
			BackupSHA256: mp.SHA256,
			Action:       "would_flash_dry_run_only_not_executed",
			WouldRunArgv: []string{"fastboot", "-s", snap.Serial, "flash", resolved, argvImage},
		})
	}

	now := time.Now()
	canonical, _ := json.Marshal(map[string]any{
		"serial": snap.Serial, "device": snap.Device, "model": snap.Model,
		"fingerprint": snap.Fingerprint, "slot": snap.Slot, "steps": planSteps,
	})
	sum := sha256.Sum256(canonical)
	writeJSON(w, map[string]any{
		"ok": true, "dry_run": true, "executable": false,
		"danger_wired": false, "flash_execution_wired": false,
		"danger_confirmation_consumed": false,
		"plan_id":                      hex.EncodeToString(sum[:]),
		"generated_at":                 now.Format(time.RFC3339),
		"expires_at":                   now.Add(flashPlanTTL).Format(time.RFC3339),
		"target": map[string]any{
			"serial": snap.Serial, "device": snap.Device, "model": snap.Model,
			"fingerprint": snap.Fingerprint, "version": snap.Version,
			"slot": snap.Slot, "connection_mode": mode,
			"battery_level": snap.Battery,
		},
		"backup": map[string]any{
			"dir": bind.Dir, "copy_dir": bind.CopyDir,
			"partitions": bind.Partitions, "verified_at": bind.VerifiedAt.Format(time.RFC3339),
			"missing_optional": manifest.MissingOptional,
			"missing_slots":    manifest.MissingSlots,
		},
		"steps": planSteps,
		"checks": []string{
			"detect fields complete (serial/device/model/fingerprint/slot)",
			"backup binding matches detected phone and hashes rechecked (main+second copy)",
			"exactly one device connected (enumeration timeout/parse failure would refuse)",
			"detect snapshot fresh (within 30 minutes) and battery gate passed",
		},
		"note": "仅 dry-run 计划回显：真刷未开放，本接口未执行任何 fastboot 命令、未消费 danger 确认；" +
			"would_run_argv_not_executed 只是计划预览，经 /exec 执行会被黑名单拦截",
	})
}
