package main

import "testing"

func TestDestructiveCommand(t *testing.T) {
	blocked := []string{
		"format C: /y", "diskpart /s x.txt", "bcdedit /delete {current}",
		"fastboot flash boot boot.img", "fastboot erase userdata",
		"fastboot flashing lock", "mkfs.ext4 /dev/sda1",
		"dd if=x of=/dev/sda", "shutdown /r /t 0",
	}
	for _, c := range blocked {
		if destructiveCommand(c) == "" {
			t.Errorf("should block: %s", c)
		}
	}
	allowed := []string{"Get-ComputerInfo", "adb devices", "fastboot devices", "dir C:\\"}
	for _, c := range allowed {
		if destructiveCommand(c) != "" {
			t.Errorf("should allow: %s", c)
		}
	}
}
