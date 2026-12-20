package main

// 防变砖第 4 项：Debian 防刷错盘。target_disk 显式指定必须在检测
// 到的磁盘列表中且非 removable/USB；磁盘列表为空 fail-closed；
// Bus=RAID 拒绝自动映射 /dev/sda。

import (
	"strings"
	"testing"
)

// withIdentity 给测试磁盘补可信身份（型号/序列号/精确容量），
// 身份不明现在 fail-closed，旧的裸 Bus 夹具不再能选盘。
func withIdentity(d diskInfo, serial string) diskInfo {
	if d.Model == "" {
		d.Model = "TestDisk " + d.BusType
	}
	d.SerialNumber = serial
	if d.SizeBytes == 0 {
		d.SizeBytes = 512110190592
	}
	return d
}

func TestResolveTargetDiskEmptyListFailClosed(t *testing.T) {
	for _, req := range []string{"", "/dev/sda", "/dev/nvme0n1"} {
		dev, errStr := resolveTargetDisk(req, nil)
		if dev != "" || errStr == "" {
			t.Errorf("空磁盘列表 req=%q 应拒绝，got dev=%q err=%q", req, dev, errStr)
		}
		if !strings.Contains(errStr, "fail-closed") {
			t.Errorf("空磁盘列表 req=%q 错误应标注 fail-closed，got %q", req, errStr)
		}
	}
	// 格式错误仍优先返回 invalid_format（保持 400 语义）。
	if _, errStr := resolveTargetDisk("/dev/sda1", nil); errStr != "invalid_format" {
		t.Errorf("分区设备应 invalid_format，got %q", errStr)
	}
}

func TestResolveTargetDiskExplicitMustBeDetected(t *testing.T) {
	disks := []diskInfo{
		withIdentity(diskInfo{Number: "0", BusType: "NVMe"}, "NVME-SN-0001"),
		withIdentity(diskInfo{Number: "1", BusType: "SATA"}, "SATA-SN-0002"),
	}
	okCases := map[string]string{
		"/dev/nvme0n1": "/dev/nvme0n1",
		"/dev/sda":     "/dev/sda",
	}
	for req, want := range okCases {
		dev, errStr := resolveTargetDisk(req, disks)
		if dev != want || errStr != "" {
			t.Errorf("显式 %s 应通过，got dev=%q err=%q", req, dev, errStr)
		}
	}
	// 不在检测列表中的设备一律拒绝：多出的 NVMe/SATA 序号、vd/mmc。
	for _, req := range []string{"/dev/nvme1n1", "/dev/sdb", "/dev/vda", "/dev/mmcblk0"} {
		dev, errStr := resolveTargetDisk(req, disks)
		if dev != "" || !strings.Contains(errStr, "不在检测到的磁盘列表中") {
			t.Errorf("显式 %s 不在列表应拒绝，got dev=%q err=%q", req, dev, errStr)
		}
	}
}

func TestResolveTargetDiskExplicitRejectsRemovableUSB(t *testing.T) {
	// USB 盘占用 sd 序号：Disk0=USB -> /dev/sda（拒绝），
	// Disk1=SATA -> /dev/sdb（可显式选）。
	disks := []diskInfo{
		withIdentity(diskInfo{Number: "0", BusType: "USB", Removable: true}, "USB-SN-0001"),
		withIdentity(diskInfo{Number: "1", BusType: "SATA"}, "SATA-SN-0002"),
	}
	if dev, errStr := resolveTargetDisk("/dev/sda", disks); dev != "" || !strings.Contains(errStr, "removable/USB") {
		t.Errorf("显式 USB 盘 /dev/sda 应拒绝，got dev=%q err=%q", dev, errStr)
	}
	if dev, errStr := resolveTargetDisk("/dev/sdb", disks); dev != "/dev/sdb" || errStr != "" {
		t.Errorf("显式内置 SATA /dev/sdb 应通过，got dev=%q err=%q", dev, errStr)
	}
	// 只有 USB 盘时显式指定也不能绕过。
	onlyUSB := []diskInfo{withIdentity(diskInfo{Number: "0", BusType: "USB"}, "USB-SN-0001")}
	if dev, errStr := resolveTargetDisk("/dev/sda", onlyUSB); dev != "" || errStr == "" {
		t.Errorf("唯一 USB 盘显式指定应拒绝，got dev=%q err=%q", dev, errStr)
	}
	// Bus 非 USB 但 Removable=True（如移动 NVMe）同样拒绝。
	remNVMe := []diskInfo{
		withIdentity(diskInfo{Number: "0", BusType: "NVMe", Removable: true}, "NVME-SN-0001"),
		withIdentity(diskInfo{Number: "1", BusType: "NVMe"}, "NVME-SN-0002"),
	}
	if dev, errStr := resolveTargetDisk("/dev/nvme0n1", remNVMe); dev != "" || !strings.Contains(errStr, "removable/USB") {
		t.Errorf("显式 removable NVMe 应拒绝，got dev=%q err=%q", dev, errStr)
	}
	if dev, errStr := resolveTargetDisk("/dev/nvme1n1", remNVMe); dev != "/dev/nvme1n1" || errStr != "" {
		t.Errorf("显式内置 NVMe /dev/nvme1n1 应通过，got dev=%q err=%q", dev, errStr)
	}
}

func TestResolveTargetDiskRAIDNoAutoMap(t *testing.T) {
	raid := []diskInfo{withIdentity(diskInfo{Number: "0", BusType: "RAID"}, "RAID-SN-0001")}
	dev, errStr := resolveTargetDisk("", raid)
	if dev != "" || !strings.Contains(errStr, "RAID") || !strings.Contains(errStr, "拒绝自动映射") {
		t.Errorf("RAID 单盘不得自动映射 /dev/sda，got dev=%q err=%q", dev, errStr)
	}
	// 显式指定且在检测列表中、非 removable 时可通过成员校验。
	if dev, errStr := resolveTargetDisk("/dev/sda", raid); dev != "/dev/sda" || errStr != "" {
		t.Errorf("RAID 显式 /dev/sda 应通过，got dev=%q err=%q", dev, errStr)
	}
	if dev, errStr := resolveTargetDisk("/dev/sdb", raid); dev != "" || errStr == "" {
		t.Errorf("RAID 显式不在列表的 /dev/sdb 应拒绝，got dev=%q err=%q", dev, errStr)
	}
}

func TestResolveTargetDiskAutoSingleDisk(t *testing.T) {
	cases := []struct {
		disk    diskInfo
		wantDev string
		wantErr string
	}{
		{diskInfo{Number: "0", BusType: "NVMe"}, "/dev/nvme0n1", ""},
		{diskInfo{Number: "0", BusType: "SATA"}, "/dev/sda", ""},
		{diskInfo{Number: "0", BusType: "USB", Removable: true}, "", "removable/USB"},
		{diskInfo{Number: "0", BusType: "SATA", Removable: true}, "", "removable/USB"},
		{diskInfo{Number: "0", BusType: "Unknown"}, "", "无法映射"},
		{diskInfo{Number: "0", BusType: "Virtual"}, "", "不自动映射"},
	}
	for _, c := range cases {
		dev, errStr := resolveTargetDisk("", []diskInfo{withIdentity(c.disk, "AUTO-SN-0001")})
		if c.wantErr == "" {
			if dev != c.wantDev || errStr != "" {
				t.Errorf("自动选盘 Bus=%s 应得 %s，got dev=%q err=%q", c.disk.BusType, c.wantDev, dev, errStr)
			}
		} else if dev != "" || !strings.Contains(errStr, c.wantErr) {
			t.Errorf("自动选盘 Bus=%s Removable=%v 应拒绝含 %q，got dev=%q err=%q",
				c.disk.BusType, c.disk.Removable, c.wantErr, dev, errStr)
		}
	}
	// 多盘未指定仍拒绝，要求显式指定。
	multi := []diskInfo{withIdentity(diskInfo{Number: "0", BusType: "NVMe"}, "NVME-SN-0001"), withIdentity(diskInfo{Number: "1", BusType: "SATA"}, "SATA-SN-0002")}
	if dev, errStr := resolveTargetDisk("", multi); dev != "" || errStr == "" {
		t.Errorf("多盘未指定应拒绝，got dev=%q err=%q", dev, errStr)
	}
}

func TestResolveTargetDiskUnmappableAndBadNumbers(t *testing.T) {
	// 未知总线无法验证成员关系，显式指定也拒绝。
	unknown := []diskInfo{withIdentity(diskInfo{Number: "0", BusType: "Unknown"}, "UNK-SN-0001")}
	if dev, errStr := resolveTargetDisk("/dev/sda", unknown); dev != "" || errStr == "" {
		t.Errorf("未知总线显式指定应拒绝，got dev=%q err=%q", dev, errStr)
	}
	// 编号重复/非数字：映射不可信，fail-closed。
	dup := []diskInfo{withIdentity(diskInfo{Number: "0", BusType: "SATA"}, "SATA-SN-0001"), withIdentity(diskInfo{Number: "0", BusType: "NVMe"}, "NVME-SN-0002")}
	if dev, errStr := resolveTargetDisk("/dev/sda", dup); dev != "" || !strings.Contains(errStr, "fail-closed") {
		t.Errorf("重复编号应 fail-closed，got dev=%q err=%q", dev, errStr)
	}
	bad := []diskInfo{withIdentity(diskInfo{Number: "x", BusType: "SATA"}, "SATA-SN-0001")}
	if dev, errStr := resolveTargetDisk("", bad); dev != "" || !strings.Contains(errStr, "fail-closed") {
		t.Errorf("非数字编号应 fail-closed，got dev=%q err=%q", dev, errStr)
	}
	// 乱序输入按 Disk Number 排序映射。
	shuffled := []diskInfo{withIdentity(diskInfo{Number: "1", BusType: "SATA"}, "SATA-SN-0002"), withIdentity(diskInfo{Number: "0", BusType: "USB", Removable: true}, "USB-SN-0001")}
	if dev, errStr := resolveTargetDisk("/dev/sdb", shuffled); dev != "/dev/sdb" || errStr != "" {
		t.Errorf("乱序列表 SATA 应映射 /dev/sdb，got dev=%q err=%q", dev, errStr)
	}
}

func TestParseDiskInfosRemovable(t *testing.T) {
	parsed := map[string]any{"DiskStyle": []string{
		"0 GPT Bus=NVMe Boot=True Removable=False 512GB",
		"1 GPT Bus=USB Boot=False Removable=True 64GB",
		"2 MBR Bus=SATA Boot=False Removable=unknown 1TB",
		"unknown",
	}}
	disks := parseDiskInfos(parsed)
	if len(disks) != 3 {
		t.Fatalf("应解析 3 块盘，got %d: %+v", len(disks), disks)
	}
	if disks[0].Removable || disks[0].BusType != "NVMe" || !disks[0].IsBoot {
		t.Errorf("Disk0 解析错误: %+v", disks[0])
	}
	if !disks[1].Removable || disks[1].BusType != "USB" {
		t.Errorf("Disk1 解析错误: %+v", disks[1])
	}
	// Removable 值异常按 removable 处理（fail-closed）。
	if !disks[2].Removable {
		t.Errorf("Removable=unknown 应按 removable 处理: %+v", disks[2])
	}
	// 旧格式无型号/序列号身份：解析结果直接喂 resolveTargetDisk
	// 全部 fail-closed（身份不明），不再只凭 /dev 名放行 NVMe。
	if dev, errStr := resolveTargetDisk("/dev/nvme0n1", disks); dev != "" || !strings.Contains(errStr, "fail-closed") {
		t.Errorf("无身份显式 NVMe 应 fail-closed，got dev=%q err=%q", dev, errStr)
	}
	for _, req := range []string{"/dev/sda", "/dev/sdb"} {
		if dev, errStr := resolveTargetDisk(req, disks); dev != "" || errStr == "" {
			t.Errorf("解析后显式 %s 应拒绝，got dev=%q err=%q", req, dev, errStr)
		}
	}
}
