package main

import (
	"context"
	"net/http"
	"os/exec"
	"runtime"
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
J UEFI $(if($env:firmware_type){$env:firmware_type}else{'unknown'})
try { J SecureBoot (Confirm-SecureBootUEFI) } catch { J SecureBoot 'unknown' }
try { Get-BitLockerVolume | ForEach-Object { J BitLocker "$($_.MountPoint) $($_.ProtectionStatus)" } } catch { J BitLocker 'unknown' }
J Model "$((Get-CimInstance Win32_ComputerSystem).Manufacturer) $((Get-CimInstance Win32_ComputerSystem).Model)"
try { Get-Disk | ForEach-Object { J DiskStyle "$($_.Number) $($_.PartitionStyle) Boot=$($_.IsBoot) $([math]::Round($_.Size/1GB))GB" } } catch { J DiskStyle 'unknown' }
J OS (Get-CimInstance Win32_OperatingSystem).Caption
`

const linuxDetect = `
echo CPU=$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2)
echo Cores=$(nproc)
echo RAM_GB=$(awk '/MemTotal/{printf "%.1f",$2/1048576}' /proc/meminfo)
lsblk -d -o NAME,SIZE,MODEL 2>/dev/null | tail -n +2 | while read l; do echo Disk=$l; done
ip -br link 2>/dev/null | while read l; do echo NIC=$l; done
echo UEFI=$([ -d /sys/firmware/efi ] && echo true || echo false)
echo OS=$(. /etc/os-release 2>/dev/null; echo $PRETTY_NAME)
`

func handleDetect(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Agent-Token") != token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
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
	resp := map[string]any{"os": runtime.GOOS, "report": string(out)}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, resp)
}
