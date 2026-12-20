package main

import (
	"encoding/base64"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

// 防变砖底线：远程 exec 拒绝明显破坏系统/数据的命令。
// 这不是完整沙箱（任意 Shell 无法靠黑名单保证安全），
// 目的是拦住误操作与 AI/客服拼错的毁灭性命令；
// 刷机/装系统必须走结构化接口+客户确认，不能靠 exec 绕过。
// 结构化刷机目前只有 dry-run 计划（/phone/flash/plan），真刷未开放，
// 所以 fastboot/adb 的刷入、解锁、擦除、sideload、进 bootloader 等
// 子命令在 exec 里一律拒绝，只放行 devices/getvar 等只读查询。
var destructivePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bformat\s+[a-z]:`),
	regexp.MustCompile(`(?i)\bdiskpart\b`),
	regexp.MustCompile(`(?i)\bbcdedit\b`),
	regexp.MustCompile(`(?i)\b(clear-disk|initialize-disk|remove-partition|format-volume)\b`),
	regexp.MustCompile(`(?i)\b(vssadmin\s+delete|wbadmin\s+delete|bcdboot)\b`),
	// fastboot 写操作全集：flash/flashall/boot/erase/format/update、
	// flashing/oem unlock|lock（含 _critical）、逻辑分区增删改、
	// snapshot 合并、切槽。工具名允许带路径/改名后缀
	// （.\tools\fastboot.exe、myfastboot 等），子命令前允许
	// -s <serial>/--slot=a/--disable-verity 等选项（.* 跨过）。
	// 只读的 devices/getvar/oem device-info/flashing
	// get_unlock_ability/reboot（普通重启）不在此列。
	regexp.MustCompile(`(?i)[\w.-]*fastboot[\w.-]*(\.exe)?\b.*\b(flash|flashall|boot|erase|format|update|flashing\s+(unlock|lock)(_critical)?|oem\s+(unlock|lock|flash|erase|format|wipe)|create-logical-partition|delete-logical-partition|resize-logical-partition|snapshot-update|set_active)\b`),
	regexp.MustCompile(`(?i)[\w.-]*fastboot[\w.-]*(\.exe)?\b.*(\s-w(\s|$)|--wipe|--set-active\b)`),
	// adb 写操作：sideload 刷包、remount 改系统分区可写、
	// shell 里 wipe/恢复出厂。devices/getprop/install/push 放行。
	regexp.MustCompile(`(?i)[\w.-]*adb[\w.-]*(\.exe)?\b.*\b(sideload|remount)\b`),
	regexp.MustCompile(`(?i)\badb\b.*(\bwipe\s+(data|cache|all)\b|--wipe_data\b|\bfactory[\s_-]*reset\b|\bmaster_clear\b)`),
	// 切到刷机模式本身也拦：进 bootloader/fastboot/recovery/sideload
	// 是手工刷机的前置步，exec 里不开放（普通 reboot 放行，救援刷完
	// 手工 fastboot reboot 不受影响）。adb shell reboot bootloader
	// 这类无 adb 前缀的写法同样命中第二条。
	regexp.MustCompile(`(?i)\b(adb|fastboot)[\w.-]*(\.exe)?\b.*\breboot\s+(bootloader|fastboot|recovery|sideload)\b`),
	regexp.MustCompile(`(?i)\breboot\s+(bootloader|fastboot|sideload)\b`),
	regexp.MustCompile(`(?i)\bheimdall\b.*\bflash\b`),
	// 给 fastboot/adb 建链接改名再调用是常见绕过，链接本身就拦。
	regexp.MustCompile(`(?i)\b(mklink|new-item)\b.*\b(fastboot|adb)(\.exe)?\b`),
	// 间接调用未知变量/环境变量且带刷机子命令：变量在本命令内
	// 有赋值时已被 resolveSimpleVars 还原，这里兜底外部变量。
	regexp.MustCompile(`(?i)(^|[\s;|&])(&|call|start-process)\s+[^\s;|&]*(\$|%)[^\s;|&]*\s+.*\b(flash|flashall|erase|sideload|flashing\s+unlock|oem\s+unlock)\b`),
	regexp.MustCompile(`(?i)\b(cmd(\.exe)?\s+/c|powershell(\.exe)?\b.*-c(ommand)?)\s+[^\s;|&]*(\$|%)[^\s;|&]*\s+.*\b(flash|flashall|erase|sideload|flashing\s+unlock|oem\s+unlock)\b`),
	regexp.MustCompile(`(?i)\bmkfs(\.\w+)?\b`),
	regexp.MustCompile(`(?i)\bdd\b.*\bof=/dev/`),
	regexp.MustCompile(`(?i)\b(shutdown|restart-computer|stop-computer)\b`),
	regexp.MustCompile(`(?i)remove-item.*(-recurse.*[a-z]:\\(windows|users|program files)|[a-z]:\\(windows|users)\\?\s)`),
	regexp.MustCompile(`(?i)\brm\s+-[a-z]*r[a-z]*f?\s+/(\s|$)`),
	regexp.MustCompile(`(?i)\brm\b[^;|&]*\s(/\*|/\s|/$|~\/?\*?(\s|$)|[a-z]:[\\/]\*?(\s|$))`),
	regexp.MustCompile(`(?i)\b(del|erase|rd|rmdir)\b[^;|&]*/s\b`),
	regexp.MustCompile(`(?i)remove-item\b.*-recurse.*(\s[a-z]:\\?(\s|$|\*)|\s\\(\s|$)|\$env:(systemroot|windir|userprofile|programfiles)|\s~\\?(\s|$))`),
	regexp.MustCompile(`(?i)remove-item\s+([a-z]:\\?|\\|~\\?|\$env:(systemroot|windir|userprofile)).*-recurse`),
	regexp.MustCompile(`(?i)\bcertutil\b.*(-urlcache|/urlcache)`),
	regexp.MustCompile(`(?i)\b(invoke-expression|iex)\b.*(invoke-webrequest|invoke-restmethod|downloadstring|https?://)`),
	regexp.MustCompile(`(?i)(downloadstring|invoke-webrequest|invoke-restmethod|\biwr\b|\birm\b|curl|wget)\b.*\|\s*(iex|invoke-expression|powershell|sh|bash)\b`),
	regexp.MustCompile(`(?i)\bbitsadmin\b.*/transfer`),
	// 补绕过：改名/复制工具、下载脚本落盘执行、编码执行一律拦。
	// 复制改名后工具名未知、黑名单认不出，唯一防线是拦复制动作本身。
	regexp.MustCompile(`(?i)\b(copy|xcopy|robocopy|cp|mv|move|ren|rename|copy-item|move-item|rename-item|new-item|mklink|ln)\b.*\b(fastboot|adb)(\.exe)?\b`),
	regexp.MustCompile(`(?i)\b(fastboot|adb)(\.exe)?\b.*\b(copy|xcopy|robocopy|cp|mv|move|ren|rename|copy-item|move-item|rename-item)\b`),
	// plain unlock/lock 子命令（flashing/oem 已覆盖）；get_unlock_ability
	// 因下划线不命中 \bunlock\b，只读放行不受影响。
	regexp.MustCompile(`(?i)[\w.-]*fastboot[\w.-]*(\.exe)?\b.*\b(unlock|lock)(_critical)?\b`),
	// reboot-bootloader / reboot-edl 连字符与 edl 模式。
	regexp.MustCompile(`(?i)\breboot[-\s]+(bootloader|fastboot|recovery|sideload|edl)\b`),
	regexp.MustCompile(`(?i)\b(adb|fastboot)[\w.-]*(\.exe)?\b.*\breboot[-\s]+(bootloader|fastboot|recovery|sideload|edl)\b`),
	// adb shell 写分区/改系统：dd 到块设备、重定向写 /dev/block、
	// flash_image/mtd/nand 写入、remount 系统分区、wipefs/mkfs/parted。
	regexp.MustCompile(`(?i)\badb\b.*\bshell\b.*(\bdd\b.*\bof=/dev/|>\s*/dev/block|flash_image|mtd_write|nandwrite|busybox\s+dd|blockdev\s+--setrw|mount\s+.*remount.*\b(system|vendor|product)\b|\b(wipefs|mkfs(\.\w+)?|sgdisk|parted|fdisk|sfdisk|blkdiscard)\b)`),
	regexp.MustCompile(`(?i)\b(wipefs|sgdisk|blkdiscard)\b`),
	regexp.MustCompile(`(?i)\b(cryptsetup\s+luks(erase|format)|nvme\s+format|hdparm\s+--security-erase|shred\b.*\s/dev/)`),
	regexp.MustCompile(`(?i)>\s*/dev/(sd[a-z]|nvme\d|mmcblk\d|block/)`),
	// 编码/间接执行：-EncodedCommand 整体拒绝（双层编码解不开，
	// 客服正常操作用明文即可）；FromBase64String/[char] 拼字接 iex、
	// -join 拼词、format 拼词、replace 变形后执行/刷机。
	regexp.MustCompile(`(?i)\bpowershell(\.exe)?\b.*\s-(e|ec|enc|encodedcommand)\b`),
	regexp.MustCompile(`(?i)(frombase64string|\[char\]|-join\b|\.replace\s*\().*\b(iex|invoke-expression|fastboot|adb|flash|sideload)\b`),
	regexp.MustCompile(`(?i)\b(iex|invoke-expression)\b.*(frombase64string|\[char\]|-join\b)`),
	// 下载落盘后执行脚本/二进制：下载到文件与执行同命令出现即拦；
	// 单独下载（allowed 测试的 -OutFile a.zip）仍放行。
	regexp.MustCompile(`(?i)(curl|wget|invoke-webrequest|invoke-restmethod|\biwr\b|\birm\b|certutil|bitsadmin|downloadfile|downloadstring)\b.*(&&|;|\|)\s*(powershell|pwsh|cmd|sh|bash|start-process|start|&|\./|\.\\).*(\.ps1|\.bat|\.cmd|\.sh|\.exe)`),
	regexp.MustCompile(`(?i)\bpowershell(\.exe)?\b.*\s-(file|f)\s+\S+\.(ps1|bat|cmd)\b`),
	regexp.MustCompile(`(?i)\bcertutil\b.*(-decode|/decode)\b.*(&&|;).*(\.exe|\.ps1|\.bat)`),
	// Linux 侧绕过 danger 的结构化操作一律拦（Debian/双系统真
	// 写入未开放，切换只走 /system/switch 的 plan 确认+回读校验）：
	// efibootmgr 全拦（含只读查看：看当前/默认系统走
	// /system/status，不靠 exec 摸引导项，更不许 exec 改 BootNext/
	// BootOrder 绕过确认与冷却）；grub-reboot/bootctl 写引导同理。
	regexp.MustCompile(`(?i)\befibootmgr\b`),
	regexp.MustCompile(`(?i)\b(grub-reboot|grub-set-default|grub2-reboot|grub2-set-default|efivar)\b`),
	regexp.MustCompile(`(?i)\bbootctl\b.*\b(set-default|set-oneshot|set-timeout|install|remove|update)\b`),
	regexp.MustCompile(`>\s*/sys/firmware/efi`),
	// 重启/关机：systemctl/loginctl 子命令与命令位置的
	// reboot/poweroff/halt 全拦（切换重启只走 /system/switch
	// plan 绑定的 reboot）。adb/fastboot reboot 是手机普通重启，
	// 不在命令位置、不命中，仍放行（见 allowed 测试）。
	regexp.MustCompile(`(?i)\b(systemctl|loginctl)\s+(--\S+\s+)*(reboot|poweroff|halt|kexec|rescue|emergency|suspend|hibernate)\b`),
	regexp.MustCompile(`(?i)(^|[;|&]\s*)(reboot|poweroff|halt)(\s|$|[;|&])`),
	regexp.MustCompile(`(?i)\b(sudo|doas)\s+(-\S+\s+)*?(reboot|poweroff|halt)\b`),
	regexp.MustCompile(`(?i)\b(command|exec|nohup|setsid|busybox|xargs)\s+(reboot|poweroff|halt)\b`),
	regexp.MustCompile(`(?i)(\b(env|timeout)\s+(\S+\s+){0,2}?|-c\s+)(reboot|poweroff|halt)\b`),
	regexp.MustCompile(`(?i)\b(init|telinit)\s+[06]\b`),
	// 分区/格式化工具全拦（含 fdisk -l 等只读用法：看盘走
	// lsblk/blkid 与 /detect，不靠 exec 摸分区表后手工改）。
	regexp.MustCompile(`(?i)\b(parted|fdisk|sfdisk|cfdisk|sgdisk|gdisk)\b`),
	regexp.MustCompile(`(?i)\b(pvcreate|vgcreate|lvcreate|pvremove|vgremove|lvremove|zpool\s+destroy|mdadm\b.*(--zero-superblock|--create|--stop|--fail|--remove))\b`),
	// dd 写块设备补空格/等号变体；cp/mv/tee/install/cat 重定向
	// 直写块设备同理（dd of=/dev/ 与 > /dev/sdX 已在上方覆盖）。
	regexp.MustCompile(`(?i)\bdd\b.*\bof\s*=\s*/dev/`),
	regexp.MustCompile(`(?i)\b(cp|mv|tee|install)\b[^;|&]*\s/dev/(sd[a-z]|nvme\d|mmcblk\d|hd[a-z]|vd[a-z]|xvd[a-z]|loop\d|dm-\d|mapper/|disk/)`),
	regexp.MustCompile(`>\s*/dev/(hd[a-z]|vd[a-z]|xvd[a-z]|loop\d|dm-\d|mapper/|disk/)`),
	// Windows 分区/卷/加密绕过：缩分区装双系统、卸卷、关 BitLocker
	// 都必须走结构化接口+客户确认，exec 里一律拦（含只读的
	// mountvol/manage-bde -status：看状态走 /detect，不靠 exec
	// 摸卷 GUID 后手工改）。Get-Partition/Get-Volume 等只读 cmdlet
	// 不在此列，仍可诊断。
	regexp.MustCompile(`(?i)\b(resize-partition|new-partition|set-partition|set-disk|add-partitionaccesspath|remove-partitionaccesspath|set-volume|optimize-volume|repair-volume)\b`),
	regexp.MustCompile(`(?i)\b(mountvol|manage-bde|reagentc|bootsect|bootcfg|diskshadow|cipher\s+/w)\b`),
	regexp.MustCompile(`(?i)\b(enable-bitlocker|disable-bitlocker|suspend-bitlocker|resume-bitlocker|clear-bitlockerautounlock|unlock-bitlocker|lock-bitlocker)\b`),
	regexp.MustCompile(`(?i)\bfsutil\s+(volume\s+(dismount|setvaliddata|setzerodata|filelayout)|dirty\s+set|file\s+setvaliddata|usn\s+deletejournal|reparsepoint\s+delete)\b`),
	regexp.MustCompile(`(?i)\bvssadmin\s+(resize|create\s+shadow)\b`),
	regexp.MustCompile(`(?i)\bchkdsk(\.exe)?\s+[a-z]:.*\s/[frx]\b`),
	// 落脚本执行绕过：把命令写进 .ps1/.bat/.cmd/.vbs/.js/.sh 再
	// 执行，等于绕过本黑名单逐条审查。写脚本文件、下载脚本文件、
	// 执行脚本文件三步任一出现即拦；客服正常操作直接写明文命令。
	// 读脚本（cat x.sh / Get-Content x.ps1）不在此列。
	regexp.MustCompile(`(?i)\b(set-content|add-content|out-file|tee-object|new-item)\b[^;|&]*\.(ps1|bat|cmd|vbs|jse?|wsf|hta|sh)\b`),
	regexp.MustCompile(`(?i)(^|[;|&]\s*)(echo|printf|cat)\b[^;|&]*>\s*[^\s;|&]*\.(ps1|bat|cmd|vbs|jse?|wsf|hta|sh)\b`),
	regexp.MustCompile(`(?i)>\s*[^\s;|&]*\.(ps1|bat|cmd|vbs|jse?|wsf|hta|sh)(\s|$|[;|&])`),
	regexp.MustCompile(`(?i)\b(curl|wget|invoke-webrequest|invoke-restmethod|iwr|irm|downloadfile|certutil|bitsadmin)\b[^;|&]*\.(ps1|bat|cmd|vbs|jse?|wsf|hta|sh)\b`),
	regexp.MustCompile(`(?i)(^|[;|&]\s*)(&|call|start|start-process|invoke-item|\.\\|\./|\.\s+)\s*[^\s;|&]*\.(ps1|bat|cmd|vbs|jse?|wsf|hta|sh)\b`),
	regexp.MustCompile(`(?i)\bcmd(\.exe)?\s+/c\s+[^;|&]*\.(bat|cmd)\b`),
	regexp.MustCompile(`(?i)\b(wscript|cscript|mshta)(\.exe)?\b`),
	regexp.MustCompile(`(?i)\b(powershell|pwsh)(\.exe)?\b.*\s-(file|f)\s+\S+\.(ps1|bat|cmd|vbs|jse?|wsf|hta)\b`),
	regexp.MustCompile(`(?i)(^|[;|&]\s*)(bash|sh|zsh|source)\s+[^\s;|&]*\.sh\b`),
	regexp.MustCompile(`(?i)\bset-executionpolicy\b`),
	// LOLBin/持久化绕过：借系统二进制执行任意代码、建计划任务/
	// 服务/Run 项绕开当次审查，exec 里一律拦。
	regexp.MustCompile(`(?i)\b(rundll32|regsvr32|installutil|regasm|regsvcs|msbuild)(\.exe)?\b`),
	regexp.MustCompile(`(?i)\b(schtasks(\.exe)?\s+/create|sc(\.exe)?\s+create|new-service)\b`),
	regexp.MustCompile(`(?i)\bwmic\s+process\s+call\s+create\b`),
	regexp.MustCompile(`(?i)\breg(\.exe)?\s+add\b[^;|&]*currentversion\\run`),
	// Linux 分区/引导绕过补漏：扩缩文件系统、LVM 改大小、装引导、
	// 挂载块设备改系统分区，与 parted/fdisk 同级全拦。
	regexp.MustCompile(`(?i)\b(resize2fs|ntfsresize|btrfs\s+filesystem\s+resize|xfs_growfs|lvresize|lvextend|lvreduce|pvresize|mkswap|grub-install|grub2-install|update-grub|kernel-install)\b`),
	regexp.MustCompile(`(?i)\bcryptsetup\b`),
	regexp.MustCompile(`(?i)(^|[;|&]\s*)(sudo\s+)?mount\s+[^;|&]*(/dev/|remount)`),
	regexp.MustCompile(`(?i)\bumount\s+(-\S+\s+)*(/|/boot|/boot/efi|/efi)(\s|$|[;|&])`),
}

var (
	// 'fast' + 'boot' / "fla"+"sh" 拼接：去掉引号后词间 + 直接粘合。
	concatPlusRe = regexp.MustCompile(`(\w)\s*\+\s*(\w)`)
	// 简单变量赋值：$x=fastboot / $x = 'flash'（引号已去）/
	// set x=fastboot / x=fastboot（bash）。值只取无空白的一段。
	varAssignRe  = regexp.MustCompile(`(?i)(?:\$|set\s+)?([a-z_][\w]*)\s*=\s*([^\s;|&()]+)`)
	base64TokRe  = regexp.MustCompile(`[A-Za-z0-9+/=_-]{24,}`)
	charCodeRe   = regexp.MustCompile(`(?i)\[char\]\s*\(?\s*(\d{2,3})`)
	zeroWidthSet = "\u200b\u200c\u200d\ufeff"
)

// normalizeCommandVariants 生成等价写法变体逐一过黑名单，覆盖
// 常见绕过：大小写（(?i)）、带路径、引号包裹、PowerShell 反引号/
// cmd ^ 转义拆词、字符串拼接、简单变量赋值后间接调用。
// 变体一：引号变空格（"fastboot" "flash" -> fastboot flash）。
// 变体二：引号删除+拼接粘合+变量还原（'fast'+'boot'、$x='flash';
// fastboot $x -> fastboot flash）。
func normalizeCommandVariants(cmd string) []string {
	s := strings.Map(func(r rune) rune {
		if strings.ContainsRune(zeroWidthSet, r) {
			return -1
		}
		return r
	}, cmd)
	// 转义拆词：fast`boot（PS）/ fast^boot（cmd）还原成 fastboot。
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "^", "")
	spaced := strings.Join(strings.Fields(
		strings.NewReplacer(`"`, " ", "'", " ").Replace(s)), " ")
	joined := strings.NewReplacer(`"`, "", "'", "").Replace(s)
	for concatPlusRe.MatchString(joined) {
		joined = concatPlusRe.ReplaceAllString(joined, "$1$2")
	}
	joined = resolveSimpleVars(joined)
	// 变量还原后可能新出现拼接（($a+$b) -> (fast+boot)），再粘合一轮。
	for concatPlusRe.MatchString(joined) {
		joined = concatPlusRe.ReplaceAllString(joined, "$1$2")
	}
	joined = resolveSimpleVars(joined)
	joined = strings.Join(strings.Fields(joined), " ")
	if joined == spaced {
		return []string{spaced}
	}
	return []string{spaced, joined}
}

// resolveSimpleVars 还原本命令内的简单变量赋值并替换引用：
// $x=fastboot; & $x flash、set x=flash & fastboot %x%、
// x=fastboot; $x boot 都还原成直写形式再过黑名单。
// 只处理值无空白的赋值；链式赋值迭代两轮。还原不全时还有
// 间接调用兜底 pattern。
func resolveSimpleVars(s string) string {
	for round := 0; round < 2; round++ {
		vars := map[string]string{}
		for _, m := range varAssignRe.FindAllStringSubmatch(s, -1) {
			name, val := strings.ToLower(m[1]), m[2]
			// 值里含 $/% 是引用别的变量，下一轮再处理；
			// 路径/选项式的值（tools\fastboot.exe、--slot=a）保留。
			if strings.ContainsAny(val, "$%") || len(val) > 200 {
				continue
			}
			vars[name] = val
		}
		if len(vars) == 0 {
			return s
		}
		changed := false
		for name, val := range vars {
			for _, ref := range []string{"$" + name, "${" + name + "}", "%" + name + "%"} {
				if strings.Contains(strings.ToLower(s), ref) {
					s = replaceFold(s, ref, val)
					changed = true
				}
			}
		}
		if !changed {
			return s
		}
	}
	return s
}

// replaceFold 大小写不敏感地替换（变量名大小写不敏感：$FB/%fb%）。
func replaceFold(s, old, new string) string {
	lower, oldLower := strings.ToLower(s), strings.ToLower(old)
	var b strings.Builder
	for {
		i := strings.Index(lower, oldLower)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(new)
		s, lower = s[i+len(old):], lower[i+len(old):]
	}
}

// decodedPayloads 提取编码载荷的明文再过一遍黑名单：
// PowerShell -EncodedCommand 的 UTF-16LE base64、
// FromBase64String 的 UTF-8 base64、[char]102+[char]97... 拼字。
// 解不出可打印文本的 token（哈希等）忽略，不误拦。
func decodedPayloads(cmd string) []string {
	var out []string
	for _, tok := range base64TokRe.FindAllString(cmd, -1) {
		for _, enc := range []*base64.Encoding{
			base64.StdEncoding, base64.RawStdEncoding,
			base64.URLEncoding, base64.RawURLEncoding,
		} {
			raw, err := enc.DecodeString(tok)
			if err != nil || len(raw) == 0 {
				continue
			}
			if text, ok := printableText(raw); ok {
				out = append(out, text)
			}
			if text, ok := printableUTF16LE(raw); ok {
				out = append(out, text)
			}
			break
		}
	}
	if codes := charCodeRe.FindAllStringSubmatch(cmd, -1); len(codes) >= 4 {
		var b strings.Builder
		for _, m := range codes {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 32 && n < 127 {
				b.WriteByte(byte(n))
			}
		}
		if b.Len() >= 4 {
			out = append(out, b.String())
		}
	}
	return out
}

func printableText(raw []byte) (string, bool) {
	for _, c := range string(raw) {
		if c != '\n' && c != '\r' && c != '\t' && !unicode.IsPrint(c) {
			return "", false
		}
	}
	return string(raw), true
}

func printableUTF16LE(raw []byte) (string, bool) {
	if len(raw) < 4 || len(raw)%2 != 0 {
		return "", false
	}
	u := make([]uint16, len(raw)/2)
	for i := range u {
		u[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	text := string(utf16.Decode(u))
	return printableText([]byte(text))
}

func destructiveCommand(cmd string) string {
	return destructiveCommandDepth(cmd, 0)
}

func destructiveCommandDepth(cmd string, depth int) string {
	for _, norm := range normalizeCommandVariants(cmd) {
		for _, re := range destructivePatterns {
			if re.MatchString(norm) {
				return re.String()
			}
		}
	}
	// 编码载荷只展开一层，防嵌套编码把检查拖成递归爆炸。
	if depth == 0 {
		for _, payload := range decodedPayloads(cmd) {
			// 载荷本身、以及载荷与原命令拼起来都查：[char] 拼出
			// 工具名、子命令明文写在外面的写法靠后者命中。
			if hit := destructiveCommandDepth(payload, depth+1); hit != "" {
				return "encoded payload: " + hit
			}
			if hit := destructiveCommandDepth(payload+" "+cmd, depth+1); hit != "" {
				return "encoded payload: " + hit
			}
		}
	}
	return ""
}
