package main

import (
	"context"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const windowsDetect = `
$ErrorActionPreference='SilentlyContinue'
function J($n,$v){ "$n=$v" }
J CPU (Get-CimInstance Win32_Processor).Name
J Cores (Get-CimInstance Win32_Processor).NumberOfLogicalProcessors
J RAM_GB ([math]::Round((Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory/1GB,1))
Get-CimInstance Win32_DiskDrive | ForEach-Object { J Disk "$($_.Model) $([math]::Round($_.Size/1GB))GB $($_.InterfaceType)" }
Get-NetAdapter -Physical | ForEach-Object { J NIC "$($_.Name) $($_.InterfaceDescription) $($_.Status)" }
$uefi = 'unknown'
try {
  $pe = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control' -Name PEFirmwareType).PEFirmwareType
  if($pe -eq 2){$uefi='UEFI'}elseif($pe -eq 1){$uefi='LegacyBIOS'}
} catch {}
if($uefi -eq 'unknown' -and $env:firmware_type){ $uefi = $env:firmware_type }
$sbVal = 'unknown'
try {
  $sb = Confirm-SecureBootUEFI
  if($sb -is [bool]){
    $sbVal = $sb
    if($uefi -eq 'unknown'){ $uefi = 'UEFI' }
  }
} catch {}
J UEFI $uefi
J SecureBoot $sbVal
$bl = $null
try { $bl = Get-BitLockerVolume } catch {}
if ($bl) { $bl | ForEach-Object { J BitLocker "$($_.MountPoint) $($_.ProtectionStatus) $($_.VolumeStatus)" } }
else {
  # 家庭版/设备加密兜底：manage-bde
  try {
    $mb = manage-bde -status $env:SystemDrive 2>$null | Select-String 'Protection Status|Conversion Status|保护状态|转换状态'
    if ($mb) { J BitLocker (($mb | ForEach-Object { $_.Line.Trim() }) -join '; ') } else { J BitLocker 'unknown' }
  } catch { J BitLocker 'unknown' }
}
J Model "$((Get-CimInstance Win32_ComputerSystem).Manufacturer) $((Get-CimInstance Win32_ComputerSystem).Model)"
# Removable 判定：BusType=USB，或 Win32_DiskDrive 按 Index 对应到
# 移动/外置介质。Debian 防刷错盘依赖此标记拒绝 removable/USB 目标盘。
$removableByIndex = @{}
try { Get-CimInstance Win32_DiskDrive | ForEach-Object { $removableByIndex[[int]$_.Index] = [bool]($_.MediaType -match 'Removable|External' -or $_.InterfaceType -eq 'USB') } } catch {}
try { Get-Disk | ForEach-Object { $rem = [bool]("$($_.BusType)" -eq 'USB' -or $removableByIndex[[int]$_.Number]); J DiskStyle "$($_.Number) $($_.PartitionStyle) Bus=$($_.BusType) Boot=$($_.IsBoot) System=$($_.IsSystem) Removable=$rem $([math]::Round($_.Size/1GB))GB" } } catch { J DiskStyle 'unknown' }
J OS (Get-CimInstance Win32_OperatingSystem).Caption
try { J IsAdmin ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator) } catch { J IsAdmin 'unknown' }
try {
  $adapters = Get-NetAdapter -Physical | Where-Object { $_.Status -eq 'Up' }
  $wifi = $adapters | Where-Object { $_.Name -match 'Wi-?Fi|WLAN' -or $_.InterfaceDescription -match 'Wireless|Wi-?Fi|802\.11' }
  $wired = $adapters | Where-Object { $_ -notin $wifi }
  J HasWiredEthernet ([bool]$wired)
  J HasWiFi ([bool]$wifi)
  J NetworkType $(if($wired -and $wifi){'Wired+WiFi'}elseif($wired){'Wired'}elseif($wifi){'WiFi'}else{'none'})
  if ($wired) { $wired | ForEach-Object { J WiredNIC "$($_.Name) | $($_.InterfaceDescription) | $($_.LinkSpeed)" } }
} catch { J NetworkType 'unknown' }
try {
  $drive = Get-PSDrive ($env:SystemDrive.TrimEnd(':'))
  J SystemDrive $env:SystemDrive
  J SystemDriveFreeGB ([math]::Round($drive.Free/1GB,1))
} catch { J SystemDriveFreeGB 'unknown' }
try {
  $hb = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Power' -Name HiberbootEnabled).HiberbootEnabled
  J FastStartup ([bool]$hb)
} catch { J FastStartup 'unknown' }
`

const linuxDetect = `
echo CPU=$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2)
echo Cores=$(nproc)
echo RAM_GB=$(awk '/MemTotal/{printf "%.1f",$2/1048576}' /proc/meminfo)
lsblk -d -o NAME,SIZE,TRAN,MODEL 2>/dev/null | tail -n +2 | while read l; do echo Disk=$l; done
ip -br link 2>/dev/null | while read l; do echo NIC=$l; done
echo UEFI=$([ -d /sys/firmware/efi ] && echo true || echo false)
echo OS=$(. /etc/os-release 2>/dev/null; echo $PRETTY_NAME)
echo IsAdmin=$([ "$(id -u)" = 0 ] && echo true || echo false)
echo SystemDriveFreeGB=$(df -BG / 2>/dev/null | awk 'NR==2{gsub("G","",$4); print $4}')
echo FastStartup=n/a
`

func parseDetectValue(k, v string) any {
	switch k {
	case "Cores":
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	case "RAM_GB", "SystemDriveFreeGB":
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	case "IsAdmin", "HasWiredEthernet", "HasWiFi", "FastStartup", "SecureBoot", "UEFI":
		if strings.EqualFold(v, "true") {
			return true
		}
		if strings.EqualFold(v, "false") {
			return false
		}
	}
	return v
}

func parseDetectReport(out string) map[string]any {
	multiKeys := map[string]bool{"Disk": true, "NIC": true, "WiredNIC": true, "BitLocker": true, "DiskStyle": true}
	parsed := map[string]any{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if multiKeys[k] {
			arr, _ := parsed[k].([]string)
			parsed[k] = append(arr, v)
		} else {
			parsed[k] = parseDetectValue(k, v)
		}
	}
	return parsed
}

func runDetect(parent context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+windowsDetect)
	case "android":
		cmd = exec.CommandContext(ctx, "sh", "-c", linuxDetect)
	default:
		cmd = exec.CommandContext(ctx, "bash", "-lc", linuxDetect)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func handleDetect(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "检测硬件信息") {
		return
	}
	defer beginRemoteOp()()
	// 检测挂 remoteContext：客户暂停即取消正在跑的检测进程，
	// 不让暂停后检测照常跑完回硬件指纹（入口 guardRemote 已拦
	// 暂停状态下新发起的 /detect）。
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	report, err := runDetect(rctx)
	resp := map[string]any{
		"os":     runtime.GOOS,
		"report": report,
		"parsed": parseDetectReport(report),
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, resp)
}
