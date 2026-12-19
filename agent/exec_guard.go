package main

import (
	"regexp"
	"strings"
)

// 防变砖底线：远程 exec 拒绝明显破坏系统/数据的命令。
// 这不是完整沙箱（任意 Shell 无法靠黑名单保证安全），
// 目的是拦住误操作与 AI/客服拼错的毁灭性命令；
// 刷机/装系统必须走结构化接口+客户确认，不能靠 exec 绕过。
var destructivePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bformat\s+[a-z]:`),
	regexp.MustCompile(`(?i)\bdiskpart\b`),
	regexp.MustCompile(`(?i)\bbcdedit\b`),
	regexp.MustCompile(`(?i)\b(clear-disk|initialize-disk|remove-partition|format-volume)\b`),
	regexp.MustCompile(`(?i)\b(vssadmin\s+delete|wbadmin\s+delete|bcdboot)\b`),
	regexp.MustCompile(`(?i)\bfastboot\b.*\b(flash|erase|flashing\s+lock|oem\s+lock)\b`),
	regexp.MustCompile(`(?i)\bmkfs(\.\w+)?\b`),
	regexp.MustCompile(`(?i)\bdd\b.*\bof=/dev/`),
	regexp.MustCompile(`(?i)\b(shutdown|restart-computer|stop-computer)\b`),
	regexp.MustCompile(`(?i)remove-item.*(-recurse.*[a-z]:\\(windows|users|program files)|[a-z]:\\(windows|users)\\?\s)`),
	regexp.MustCompile(`(?i)\brm\s+-[a-z]*r[a-z]*f?\s+/(\s|$)`),
}

func destructiveCommand(cmd string) string {
	// 去掉引号与多余空白，降低简单拼接绕过（仍非完整防护）
	norm := strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(cmd, "\"", " "), "'", " ")), " ")
	for _, re := range destructivePatterns {
		if re.MatchString(norm) {
			return re.String()
		}
	}
	return ""
}
