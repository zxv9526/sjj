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
