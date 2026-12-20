package main

import (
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
// 版本/槽位/解锁状态、每步分区与镜像名+哈希、备份覆盖、单设备
// 与电量。校验通过后把单一服务端计划对象（DangerPlan，绑
// serial/机型/指纹/槽位/解锁/备份目录/必需清单/每步镜像与备份
// 哈希）保存下来并回 plan_id+过期时刻；danger 弹窗只能引用这份
// plan_id，客户确认后生成一次性 nonce。生成/重生成 dry-run 与
// peek 校验都不消费确认。明确不执行任何 fastboot 命令
// （danger_wired=false、flash_execution_wired=false、
// executable=false，真刷未开放）。将来真刷接口必须另行实现并
// 一次性消费 plan_id+nonce，不能把 dry-run 本身当授权。
//
// 请求（JSON）：
//	{"serial":"...","device":"...",
//	 "steps":[{"partition":"boot","image_name":"patched-boot.img",
//	            "image_sha256":"<64hex>"}]}
// 每步必须带 image_name+image_sha256：计划要绑镜像哈希，无哈希
// 的简写不生成可确认计划。serial/device 可省略，传了必须与
// detect/备份绑定一致。任一前置不满足（无有效备份绑定、绑定
// 哈希复检失败、detect 字段缺失或与绑定不一致、Bootloader
// 锁定/解锁状态未知、单设备枚举超时/解析失败、电量不足、分区
// 未知/机型实际不存在/重复/槽位对不上、必需备份未覆盖该分区
// 当前槽）一律拒绝生成计划（fail closed），不回半份计划、
// 不保存计划。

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
	if err := unlockGateError(snap); err != nil {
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
	required := requiredBackupPartitionsFor(snap)
	if err := manifestCoversRequired(manifest, snap.Slot, required); err != nil {
		fail("backup manifest does not cover required partitions for this device: " + err.Error())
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
		if present, known := snap.hasDevicePartition(base); known && !present {
			fail(fmt.Sprintf("partition %q not present on this device per partition table", base))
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
		if imageName == "" || imageName != filepath.Base(imageName) ||
			strings.ContainsAny(imageName, "\r\n") || len([]rune(imageName)) > 200 {
			fail(fmt.Sprintf("image_name required (basename only) for partition %q: plan must bind the image", resolved))
			return
		}
		imageSHA := strings.ToLower(strings.TrimSpace(st.ImageSHA))
		if !planSHARe.MatchString(imageSHA) {
			fail(fmt.Sprintf("image_sha256 required (64 hex) for partition %q: plan must bind the image hash", resolved))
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
		planSteps = append(planSteps, planStep{
			Order: i + 1, Partition: part, ResolvedPartition: resolved,
			ImageName: imageName, ImageSHA256: imageSHA,
			BackupPartition: backupName, BackupFile: mp.File,
			BackupSHA256: mp.SHA256,
			Action:       "would_flash_dry_run_only_not_executed",
			WouldRunArgv: []string{"fastboot", "-s", snap.Serial, "flash", resolved, argvImage},
		})
	}

	// 单一服务端计划对象：绑 serial/机型/指纹/槽位/解锁/备份与
	// 每步镜像+备份哈希，保存后 plan_id 才有效（5 分钟过期，
	// 新计划顶替旧计划）。dry-run 不消费 danger 确认/nonce。
	dangerSteps := make([]DangerPlanStep, 0, len(planSteps))
	resolvedParts := make([]string, 0, len(planSteps))
	for _, ps := range planSteps {
		dangerSteps = append(dangerSteps, DangerPlanStep{
			Partition: ps.ResolvedPartition, ImageName: ps.ImageName,
			ImageSHA: ps.ImageSHA256, BackupPartition: ps.BackupPartition,
			BackupSHA: ps.BackupSHA256})
		resolvedParts = append(resolvedParts, ps.ResolvedPartition)
	}
	plan := &DangerPlan{
		Op: "phone_flash", Device: snap.Serial, Serial: snap.Serial,
		Partition:  strings.Join(resolvedParts, ","),
		EraseScope: strings.Join(resolvedParts, ",") + " 分区",
		Reversible: true,
		Codename:   snap.Device, Model: snap.Model,
		Fingerprint: snap.Fingerprint, Version: snap.Version,
		Slot: snap.Slot, UnlockState: snap.UnlockState,
		BackupDir: bind.Dir, BackupCopyDir: bind.CopyDir,
		RequiredPartitions: required, Steps: dangerSteps,
	}
	if len(dangerSteps) == 1 {
		plan.ImageName, plan.ImageSHA = dangerSteps[0].ImageName, dangerSteps[0].ImageSHA
	}
	planID, expiresAt, err := storeFlashPlan(plan, flashPlanTTL)
	if err != nil {
		fail("store flash plan failed: " + err.Error())
		return
	}
	now := time.Now()
	writeJSON(w, map[string]any{
		"ok": true, "dry_run": true, "executable": false,
		"danger_wired": false, "flash_execution_wired": false,
		"danger_confirmation_consumed": false,
		"plan_id":                      planID,
		"plan_stored":                  true,
		"plan":                         plan,
		"generated_at":                 now.Format(time.RFC3339),
		"expires_at":                   expiresAt.Format(time.RFC3339),
		"target": map[string]any{
			"serial": snap.Serial, "device": snap.Device, "model": snap.Model,
			"fingerprint": snap.Fingerprint, "version": snap.Version,
			"slot": snap.Slot, "connection_mode": mode,
			"battery_level": snap.Battery, "unlock_state": snap.UnlockState,
			"device_partitions":          snap.DevicePartitions,
			"partition_table_known":      snap.PartitionsKnown,
			"required_backup_partitions": required,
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
			"bootloader unlocked (locked/unknown would refuse)",
			"plan stored server-side bound to serial/image hashes/backup; dry-run did not consume danger confirmation",
		},
		"note": "仅 dry-run 计划：已保存服务端计划对象（plan_id 5 分钟过期），真刷未开放，本接口未执行任何 fastboot 命令、未消费 danger 确认；" +
			"danger 弹窗须引用此 plan_id，would_run_argv_not_executed 只是计划预览，经 /exec 执行会被黑名单拦截",
	})
}
