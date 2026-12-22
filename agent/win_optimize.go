package main

// Windows 精简优化（保留原 Windows 与授权，不刷第三方精简镜像）：
// 小主机性能达标、建议双系统时（classifyDual=dual，或已装好双
// 系统且内存达标），在保留的 Windows 一侧做可逆的精简优化：
// 关快速启动/常见非必需自启/后台应用/小组件/Game Bar、电源高
// 性能、视觉效果偏性能、停用非必需服务、卸载常见预装推广应用
// （仅当前用户）、关休眠。全部是固定白名单项，客服/APK 不能传
// 任意命令、任意注册表路径或任意服务名。
//
// 安全链路与双系统切换一致：dry-run 先检测分级+探当前状态快照，
// 生成绑定「所选项+快照哈希」的 danger plan；客户在本机弹窗
// 确认后，正式执行重新探快照，快照变了 plan_id 就变、旧确认
// 自动失效。执行前先建系统还原点并把逐项快照落盘成记录；
// 还原点建不成就中止、一样都不改。回滚按记录里的快照逐项
// 还原，同样走 danger plan 本机确认。暂停远程控制时 dry-run/
// 执行/回滚一律拒绝。双系统安装真写入不在本功能范围内，未开放。
//
// 诚实边界：本功能未经真机 Windows 验证（见 README/PLAN）；
// HKCU 类项（自启/小组件/后台应用/预装应用）作用于 agent 进程
// 当前用户，客户双击 exe 并以同一用户提权时即客户本人账户。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type winOptOption struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Desc    string `json:"desc"`
	Default bool   `json:"default"`
}

var winOptCatalog = []winOptOption{
	{"fast_startup_off", "关闭快速启动", "双系统推荐：避免 Windows 快速启动锁住磁盘、影响 Debian 访问与切换；可回滚", true},
	{"power_high_performance", "电源计划：高性能", "插电小主机性能优先，耗电略增；回滚恢复原电源计划", true},
	{"startup_bloat_off", "关闭常见非必需自启", "只关白名单（Spotify/Teams/Adobe/Skype/iTunes 等）的开机自启，不删程序；可回滚", true},
	{"widgets_off", "关闭资讯小组件", "关任务栏小组件（天气资讯），少后台刷新；可回滚", true},
	{"background_apps_off", "关闭后台应用", "禁止应用在后台运行，省内存；通知类应用可能受影响，可回滚", false},
	{"game_bar_off", "关闭 Xbox Game Bar", "关游戏录制叠加层；不用游戏录制时建议关，可回滚", false},
	{"visual_effects_performance", "视觉效果偏性能", "动画特效调为性能优先，界面略朴素；可回滚", false},
	{"services_bloat_off", "停用非必需服务", "只停白名单服务（Xbox/地图/传真/零售演示/DiagTrack/SysMain），不碰杀毒与更新；可回滚", false},
	{"preinstalled_apps_remove", "卸载常见预装推广应用", "只卸白名单预装（新闻/天气/Solitaire/推广应用等），仅当前用户、保留系统级包可重装回滚", false},
	{"hibernation_off", "关闭休眠释放空间", "删除休眠文件腾磁盘空间，快速启动随之不可用；睡眠不受影响，可回滚", false},
}

func winOptOptionByID(id string) (winOptOption, bool) {
	for _, o := range winOptCatalog {
		if o.ID == id {
			return o, true
		}
	}
	return winOptOption{}, false
}

// validateWinOptOptions 校验并规范化所选项：只认白名单、去重、
// 按目录顺序排序（plan 绑定与所选顺序无关）。
func validateWinOptOptions(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("至少选择一项优化")
	}
	if len(in) > len(winOptCatalog) {
		return nil, fmt.Errorf("优化项过多")
	}
	seen := map[string]bool{}
	for _, id := range in {
		id = strings.TrimSpace(id)
		if _, ok := winOptOptionByID(id); !ok {
			return nil, fmt.Errorf("未知优化项 %q（只允许固定白名单项）", id)
		}
		seen[id] = true
	}
	var out []string
	for _, o := range winOptCatalog {
		if seen[o.ID] {
			out = append(out, o.ID)
		}
	}
	return out, nil
}

func winOptHas(options []string, id string) bool {
	for _, o := range options {
		if o == id {
			return true
		}
	}
	return false
}

// ---- 白名单细节（注册表/服务/自启/预装应用）----

type winOptRegEntry struct {
	ID         string // 快照标识
	OptionID   string
	Path       string // PowerShell 注册表路径
	Name       string
	ApplyValue int
}

var winOptRegEntries = []winOptRegEntry{
	{"fast_startup", "fast_startup_off", `HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Power`, "HiberbootEnabled", 0},
	{"widgets", "widgets_off", `HKCU:\Software\Microsoft\Windows\CurrentVersion\Explorer\Advanced`, "TaskbarDa", 0},
	{"background_apps", "background_apps_off", `HKCU:\Software\Microsoft\Windows\CurrentVersion\BackgroundAccessApplications`, "GlobalUserDisabled", 1},
	{"game_bar_capture", "game_bar_off", `HKCU:\Software\Microsoft\Windows\CurrentVersion\GameDVR`, "AppCaptureEnabled", 0},
	{"game_bar_dvr", "game_bar_off", `HKCU:\System\GameConfigStore`, "GameDVR_Enabled", 0},
	{"visual_effects", "visual_effects_performance", `HKCU:\Software\Microsoft\Windows\CurrentVersion\Explorer\VisualEffects`, "VisualFXSetting", 2},
}

func winOptRegByID(id string) (winOptRegEntry, bool) {
	for _, e := range winOptRegEntries {
		if e.ID == id {
			return e, true
		}
	}
	return winOptRegEntry{}, false
}

// 非必需服务白名单：不含杀毒（WinDefend）、更新（wuauserv）、
// 搜索（WSearch，关了影响文件搜索）等关键服务。
var winOptServices = []string{
	"DiagTrack", "SysMain", "MapsBroker", "RetailDemo", "Fax",
	"XblAuthManager", "XblGameSave", "XboxGipSvc", "XboxNetApiSvc",
}

// 自启白名单关键词：自启项名字或命令含任一关键词才关。
var winOptStartupPatterns = []string{
	"spotify", "teams", "adobe", "ccxprocess", "skype",
	"ituneshelper", "quicktime",
}

// 预装推广应用白名单（包名精确匹配，只卸当前用户）。
var winOptApps = []string{
	"Microsoft.BingNews", "Microsoft.BingWeather", "Microsoft.GetHelp",
	"Microsoft.Getstarted", "Microsoft.MicrosoftSolitaireCollection",
	"Microsoft.People", "Microsoft.WindowsFeedbackHub",
	"Microsoft.WindowsMaps", "Microsoft.YourPhone",
	"Clipchamp.Clipchamp", "MicrosoftTeams",
	"SpotifyAB.SpotifyMusic", "king.com.CandyCrushSaga",
	"BytedancePte.Ltd.TikTok",
}

const winOptHighPerfGUID = "8c5e7fda-e8bf-4a96-9a85-a6e23a8c635c"

// ---- 快照与记录 ----

type winOptRegSnap struct {
	ID     string `json:"id"`
	Exists bool   `json:"exists"`
	Value  *int   `json:"value,omitempty"`
}

type winOptSvcSnap struct {
	Name      string `json:"name"`
	Exists    bool   `json:"exists"`
	StartType string `json:"start_type,omitempty"`
	Status    string `json:"status,omitempty"`
}

type winOptStartupSnap struct {
	Scope          string `json:"scope"` // HKCU / HKLM
	Name           string `json:"name"`
	Command        string `json:"command"`
	ApprovedExists bool   `json:"approved_exists"`
	ApprovedB64    string `json:"approved_b64,omitempty"`
}

type winOptAppSnap struct {
	Name            string `json:"name"`
	PackageFullName string `json:"package_full_name"`
	InstallLocation string `json:"install_location"`
}

type winOptSnapshot struct {
	Username        string              `json:"username"`
	PowerSchemeGUID string              `json:"power_scheme_guid,omitempty"`
	HibernateValue  *int                `json:"hibernate_value,omitempty"`
	Registry        []winOptRegSnap     `json:"registry"`
	Services        []winOptSvcSnap     `json:"services"`
	Startup         []winOptStartupSnap `json:"startup"`
	Apps            []winOptAppSnap     `json:"apps"`
}

// flexList 容忍 PowerShell ConvertTo-Json 把单元素数组压成对象、
// 空数组压成 null 的输出。
type flexList[T any] []T

func (f *flexList[T]) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*f = nil
		return nil
	}
	var arr []T
	if err := json.Unmarshal(b, &arr); err == nil {
		*f = arr
		return nil
	}
	var one T
	if err := json.Unmarshal(b, &one); err != nil {
		return err
	}
	*f = []T{one}
	return nil
}

type winOptSnapshotWire struct {
	Username        string                      `json:"username"`
	PowerSchemeGUID string                      `json:"power_scheme_guid"`
	HibernateValue  *int                        `json:"hibernate_value"`
	Registry        flexList[winOptRegSnap]     `json:"registry"`
	Services        flexList[winOptSvcSnap]     `json:"services"`
	Startup         flexList[winOptStartupSnap] `json:"startup"`
	Apps            flexList[winOptAppSnap]     `json:"apps"`
}

func parseWinOptSnapshot(out string) (*winOptSnapshot, error) {
	// PowerShell 偶有警告行混在 JSON 前，取第一个 { 起解析。
	i := strings.Index(out, "{")
	if i < 0 {
		return nil, fmt.Errorf("探状态无 JSON 输出：%s", strings.TrimSpace(out))
	}
	var w winOptSnapshotWire
	if err := json.Unmarshal([]byte(out[i:]), &w); err != nil {
		return nil, fmt.Errorf("探状态 JSON 解析失败：%v", err)
	}
	s := &winOptSnapshot{
		Username: w.Username, PowerSchemeGUID: strings.ToLower(w.PowerSchemeGUID),
		HibernateValue: w.HibernateValue,
		Registry:       []winOptRegSnap(w.Registry), Services: []winOptSvcSnap(w.Services),
		Startup: []winOptStartupSnap(w.Startup), Apps: []winOptAppSnap(w.Apps),
	}
	if s.Registry == nil {
		s.Registry = []winOptRegSnap{}
	}
	if s.Services == nil {
		s.Services = []winOptSvcSnap{}
	}
	if s.Startup == nil {
		s.Startup = []winOptStartupSnap{}
	}
	if s.Apps == nil {
		s.Apps = []winOptAppSnap{}
	}
	sort.Slice(s.Registry, func(a, b int) bool { return s.Registry[a].ID < s.Registry[b].ID })
	sort.Slice(s.Services, func(a, b int) bool { return s.Services[a].Name < s.Services[b].Name })
	sort.Slice(s.Startup, func(a, b int) bool {
		if s.Startup[a].Scope != s.Startup[b].Scope {
			return s.Startup[a].Scope < s.Startup[b].Scope
		}
		return s.Startup[a].Name < s.Startup[b].Name
	})
	sort.Slice(s.Apps, func(a, b int) bool { return s.Apps[a].Name < s.Apps[b].Name })
	return s, nil
}

var (
	winOptGUIDRe      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	winOptRecordIDRe  = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)
	winOptSvcStartSet = map[string]bool{
		"Automatic": true, "AutomaticDelayedStart": true,
		"Manual": true, "Disabled": true,
	}
)

// validateWinOptSnapshot 快照内容逐项对白名单校验：探状态脚本
// 输出（或落盘记录被篡改）里出现白名单外服务/注册表/应用、
// 注入字符等一律拒绝，绝不拿去拼回滚脚本。
func validateWinOptSnapshot(s *winOptSnapshot) error {
	if s == nil {
		return fmt.Errorf("snapshot required")
	}
	if len(s.Username) > 128 || strings.ContainsAny(s.Username, "\r\n'\"") {
		return fmt.Errorf("snapshot username invalid")
	}
	if s.PowerSchemeGUID != "" && !winOptGUIDRe.MatchString(s.PowerSchemeGUID) {
		return fmt.Errorf("snapshot power scheme guid invalid")
	}
	for _, r := range s.Registry {
		if _, ok := winOptRegByID(r.ID); !ok {
			return fmt.Errorf("snapshot registry id %q not in allowlist", r.ID)
		}
	}
	svcAllow := map[string]bool{}
	for _, n := range winOptServices {
		svcAllow[n] = true
	}
	for _, v := range s.Services {
		if !svcAllow[v.Name] {
			return fmt.Errorf("snapshot service %q not in allowlist", v.Name)
		}
		if v.Exists && !winOptSvcStartSet[v.StartType] {
			return fmt.Errorf("snapshot service %s start_type %q invalid", v.Name, v.StartType)
		}
		if v.Status != "" && v.Status != "Running" && v.Status != "Stopped" &&
			v.Status != "Paused" && !strings.HasSuffix(v.Status, "Pending") {
			return fmt.Errorf("snapshot service %s status %q invalid", v.Name, v.Status)
		}
	}
	for _, st := range s.Startup {
		if st.Scope != "HKCU" && st.Scope != "HKLM" {
			return fmt.Errorf("snapshot startup scope %q invalid", st.Scope)
		}
		if st.Name == "" || len([]rune(st.Name)) > 200 ||
			strings.ContainsAny(st.Name, "\r\n") || len(st.Command) > 1000 ||
			strings.ContainsAny(st.Command, "\r\n") {
			return fmt.Errorf("snapshot startup entry invalid")
		}
		low := strings.ToLower(st.Name + " " + st.Command)
		hit := false
		for _, p := range winOptStartupPatterns {
			if strings.Contains(low, p) {
				hit = true
				break
			}
		}
		if !hit {
			return fmt.Errorf("snapshot startup %q not in allowlist", st.Name)
		}
		if st.ApprovedB64 != "" {
			b, err := base64.StdEncoding.DecodeString(st.ApprovedB64)
			if err != nil || len(b) == 0 || len(b) > 64 {
				return fmt.Errorf("snapshot startup approved bytes invalid")
			}
		}
	}
	appAllow := map[string]bool{}
	for _, n := range winOptApps {
		appAllow[n] = true
	}
	for _, a := range s.Apps {
		if !appAllow[a.Name] {
			return fmt.Errorf("snapshot app %q not in allowlist", a.Name)
		}
		if len(a.PackageFullName) > 300 || strings.ContainsAny(a.PackageFullName, "\r\n'\"") {
			return fmt.Errorf("snapshot app package name invalid")
		}
		loc := strings.ReplaceAll(a.InstallLocation, "/", `\`)
		low := strings.ToLower(loc)
		if len(loc) > 500 || strings.ContainsAny(loc, "\r\n'\"") ||
			!(strings.Contains(low, `\windowsapps\`) || strings.Contains(low, `\systemapps\`)) {
			return fmt.Errorf("snapshot app install location invalid")
		}
	}
	return nil
}

func winOptSnapshotHash(s *winOptSnapshot) string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type winOptStepResult struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

type winOptRecord struct {
	ID              string             `json:"id"`
	CreatedAt       string             `json:"created_at"`
	Options         []string           `json:"options"`
	Snapshot        *winOptSnapshot    `json:"snapshot"`
	SnapshotHash    string             `json:"snapshot_hash"`
	PlanID          string             `json:"plan_id"`
	Status          string             `json:"status"` // applying/applied/partial/failed/rolled_back/rollback_partial
	RestorePoint    string             `json:"restore_point"`
	Results         []winOptStepResult `json:"results,omitempty"`
	RolledBackAt    string             `json:"rolled_back_at,omitempty"`
	RollbackResults []winOptStepResult `json:"rollback_results,omitempty"`
}

func winOptRecordDir() string {
	if chatStateDir == "" {
		return ""
	}
	return filepath.Join(chatStateDir, "windows-optimize")
}

func saveWinOptRecord(rec *winOptRecord) error {
	dir := winOptRecordDir()
	if dir == "" {
		return fmt.Errorf("state dir unknown")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".tmp-"+rec.ID+".json")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, rec.ID+".json"))
}

func loadWinOptRecord(id string) (*winOptRecord, error) {
	if !winOptRecordIDRe.MatchString(id) {
		return nil, fmt.Errorf("record_id 格式不对")
	}
	dir := winOptRecordDir()
	if dir == "" {
		return nil, fmt.Errorf("state dir unknown")
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil, fmt.Errorf("找不到优化记录 %s", id)
	}
	var rec winOptRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("优化记录损坏：%v", err)
	}
	if rec.ID != id {
		return nil, fmt.Errorf("优化记录 id 不一致，已拒绝")
	}
	if _, err := validateWinOptOptions(rec.Options); err != nil {
		return nil, err
	}
	if err := validateWinOptSnapshot(rec.Snapshot); err != nil {
		return nil, err
	}
	if winOptSnapshotHash(rec.Snapshot) != rec.SnapshotHash {
		return nil, fmt.Errorf("优化记录快照哈希不一致（可能被篡改），已拒绝")
	}
	return &rec, nil
}

func latestWinOptRecord() *winOptRecord {
	dir := winOptRecordDir()
	if dir == "" {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			ids = append(ids, strings.TrimSuffix(e.Name(), ".json"))
		}
	}
	sort.Strings(ids)
	for i := len(ids) - 1; i >= 0; i-- {
		if rec, err := loadWinOptRecord(ids[i]); err == nil {
			return rec
		}
	}
	return nil
}

func winOptRecordSummary(rec *winOptRecord) map[string]any {
	if rec == nil {
		return nil
	}
	return map[string]any{
		"id": rec.ID, "created_at": rec.CreatedAt, "options": rec.Options,
		"status": rec.Status, "restore_point": rec.RestorePoint,
		"rolled_back_at": rec.RolledBackAt,
		// applying：执行中进程崩溃/断电留下的记录，快照已落盘，
		// 按快照回滚是幂等的，必须给回滚入口，不能卡死。
		"can_rollback": rec.Status == "applied" || rec.Status == "partial" ||
			rec.Status == "rollback_partial" || rec.Status == "applying",
	}
}

// ---- 分级达标判定 ----

// winOptimizeEligibility 纯判定：当前 Windows + 管理员 + 内存达标
// +（双系统分级 dual，或已装好双系统有 Debian 引导项）。
// 已装双系统后空闲空间可能已 <80G，不因这个把优化入口关掉。
func winOptimizeEligibility(isWindows, isAdmin bool, advice dualAdvice, hasDebianEntry bool) (bool, []string) {
	var reasons []string
	if !isWindows {
		reasons = append(reasons, "当前不是 Windows 系统，精简优化只作用于保留的 Windows")
	}
	if !isAdmin {
		reasons = append(reasons, "当前不是管理员权限，请先在小主机界面一键以管理员身份重启 agent")
	}
	if advice.RAMGB < dualMinRAMGB {
		reasons = append(reasons, fmt.Sprintf("内存 %.1fG < %.0fG，性能未达双系统分级，不提供精简优化（建议只刷 Debian）", advice.RAMGB, dualMinRAMGB))
	}
	if advice.Recommendation != "dual" && !hasDebianEntry {
		reasons = append(reasons, "双系统检测分级未达标且未发现已装好的 Debian 引导项，不提供精简优化")
		reasons = append(reasons, advice.Reasons...)
	}
	return len(reasons) == 0, reasons
}

// ---- PowerShell 脚本生成（只拼白名单与已校验快照）----

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func winOptProbeScript(options []string) string {
	var b strings.Builder
	b.WriteString("$ErrorActionPreference='SilentlyContinue'\n")
	b.WriteString("$reg=@(); $svc=@(); $startup=@(); $apps=@(); $power=''; $hib=$null\n")
	for _, e := range winOptRegEntries {
		if !winOptHas(options, e.OptionID) {
			continue
		}
		fmt.Fprintf(&b, "try { $v=Get-ItemPropertyValue -Path %s -Name %s -ErrorAction Stop; $reg+=,[pscustomobject]@{id=%s;exists=$true;value=[int]$v} } catch { $reg+=,[pscustomobject]@{id=%s;exists=$false} }\n",
			psQuote(e.Path), psQuote(e.Name), psQuote(e.ID), psQuote(e.ID))
	}
	if winOptHas(options, "power_high_performance") {
		b.WriteString("try { $o=powercfg /getactivescheme; if($o -match '[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}') { $power=$Matches[0].ToLower() } } catch {}\n")
	}
	if winOptHas(options, "hibernation_off") {
		b.WriteString("try { $hib=[int](Get-ItemPropertyValue -Path 'HKLM:\\SYSTEM\\CurrentControlSet\\Control\\Power' -Name HibernateEnabled -ErrorAction Stop) } catch { $hib=0 }\n")
	}
	if winOptHas(options, "services_bloat_off") {
		for _, n := range winOptServices {
			fmt.Fprintf(&b, "try { $s=Get-Service -Name %s -ErrorAction Stop; $svc+=,[pscustomobject]@{name=%s;exists=$true;start_type=[string]$s.StartType;status=[string]$s.Status} } catch { $svc+=,[pscustomobject]@{name=%s;exists=$false} }\n",
				psQuote(n), psQuote(n), psQuote(n))
		}
	}
	if winOptHas(options, "startup_bloat_off") {
		pats := make([]string, len(winOptStartupPatterns))
		for i, p := range winOptStartupPatterns {
			pats[i] = psQuote(p)
		}
		fmt.Fprintf(&b, "$pats=@(%s)\n", strings.Join(pats, ","))
		b.WriteString(`foreach($scope in @('HKCU','HKLM')){
  $runPath = $scope + ':\Software\Microsoft\Windows\CurrentVersion\Run'
  $apprPath = $scope + ':\Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run'
  try { $props=(Get-ItemProperty -Path $runPath -ErrorAction Stop).PSObject.Properties } catch { continue }
  foreach($p in $props){
    if($p.Name -like 'PS*'){ continue }
    $cmd=[string]$p.Value; $low=($p.Name+' '+$cmd).ToLower(); $hit=$false
    foreach($pat in $pats){ if($low.Contains($pat)){ $hit=$true; break } }
    if(-not $hit){ continue }
    $ae=$false; $ab=''
    try { $av=Get-ItemPropertyValue -Path $apprPath -Name $p.Name -ErrorAction Stop; $ae=$true; $ab=[Convert]::ToBase64String([byte[]]$av) } catch {}
    $startup+=,[pscustomobject]@{scope=$scope;name=[string]$p.Name;command=$cmd;approved_exists=$ae;approved_b64=$ab}
  }
}
`)
	}
	if winOptHas(options, "preinstalled_apps_remove") {
		for _, n := range winOptApps {
			fmt.Fprintf(&b, "try { Get-AppxPackage -Name %s -ErrorAction Stop | ForEach-Object { $apps+=,[pscustomobject]@{name=%s;package_full_name=[string]$_.PackageFullName;install_location=[string]$_.InstallLocation} } } catch {}\n",
				psQuote(n), psQuote(n))
		}
	}
	b.WriteString("[pscustomobject]@{username=[string]$env:USERNAME;power_scheme_guid=$power;hibernate_value=$hib;registry=@($reg);services=@($svc);startup=@($startup);apps=@($apps)} | ConvertTo-Json -Depth 6 -Compress\n")
	return b.String()
}

const winOptStepPrelude = `$ErrorActionPreference='Continue'
$results=@()
function Step($id,$block){ try { & $block; $script:results+=,[pscustomobject]@{id=$id;ok=$true;detail=''} } catch { $script:results+=,[pscustomobject]@{id=$id;ok=$false;detail=[string]$_.Exception.Message} } }
`

func winOptApplyScript(options []string, snap *winOptSnapshot) string {
	var b strings.Builder
	b.WriteString(winOptStepPrelude)
	for _, e := range winOptRegEntries {
		if !winOptHas(options, e.OptionID) {
			continue
		}
		fmt.Fprintf(&b, "Step %s { if(-not (Test-Path %s)){ New-Item -Path %s -Force | Out-Null }; New-ItemProperty -Path %s -Name %s -Value %d -PropertyType DWord -Force | Out-Null }\n",
			psQuote(e.OptionID+":"+e.ID), psQuote(e.Path), psQuote(e.Path),
			psQuote(e.Path), psQuote(e.Name), e.ApplyValue)
	}
	if winOptHas(options, "power_high_performance") {
		fmt.Fprintf(&b, "Step 'power_high_performance' { powercfg /setactive %s | Out-Null; if($LASTEXITCODE -ne 0){ throw \"powercfg setactive exit $LASTEXITCODE\" } }\n", winOptHighPerfGUID)
	}
	if winOptHas(options, "hibernation_off") {
		b.WriteString("Step 'hibernation_off' { powercfg /hibernate off | Out-Null; if($LASTEXITCODE -ne 0){ throw \"powercfg hibernate exit $LASTEXITCODE\" } }\n")
	}
	if winOptHas(options, "services_bloat_off") {
		for _, v := range snap.Services {
			if !v.Exists {
				continue
			}
			fmt.Fprintf(&b, "Step %s { Set-Service -Name %s -StartupType Disabled -ErrorAction Stop; Stop-Service -Name %s -Force -ErrorAction SilentlyContinue }\n",
				psQuote("service:"+v.Name), psQuote(v.Name), psQuote(v.Name))
		}
	}
	if winOptHas(options, "startup_bloat_off") {
		for _, st := range snap.Startup {
			appr := st.Scope + `:\Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
			fmt.Fprintf(&b, "Step %s { $p=%s; if(-not (Test-Path $p)){ New-Item -Path $p -Force | Out-Null }; $bytes=[byte[]](3,0,0,0,0,0,0,0,0,0,0,0); try { $old=[byte[]](Get-ItemPropertyValue -Path $p -Name %s -ErrorAction Stop); if($old.Length -gt 0){ $bytes=$old; $bytes[0]=3 } } catch {}; New-ItemProperty -Path $p -Name %s -Value $bytes -PropertyType Binary -Force | Out-Null }\n",
				psQuote("startup:"+st.Scope+":"+st.Name), psQuote(appr), psQuote(st.Name), psQuote(st.Name))
		}
	}
	if winOptHas(options, "preinstalled_apps_remove") {
		for _, a := range snap.Apps {
			fmt.Fprintf(&b, "Step %s { Get-AppxPackage -Name %s -ErrorAction Stop | Remove-AppxPackage -ErrorAction Stop }\n",
				psQuote("app:"+a.Name), psQuote(a.Name))
		}
	}
	b.WriteString("[pscustomobject]@{results=@($results)} | ConvertTo-Json -Depth 5 -Compress\n")
	return b.String()
}

func winOptRollbackScript(options []string, snap *winOptSnapshot) string {
	var b strings.Builder
	b.WriteString(winOptStepPrelude)
	for _, r := range snap.Registry {
		e, ok := winOptRegByID(r.ID)
		if !ok {
			continue
		}
		if r.Exists && r.Value != nil {
			fmt.Fprintf(&b, "Step %s { if(-not (Test-Path %s)){ New-Item -Path %s -Force | Out-Null }; New-ItemProperty -Path %s -Name %s -Value %d -PropertyType DWord -Force | Out-Null }\n",
				psQuote("rollback:"+e.ID), psQuote(e.Path), psQuote(e.Path),
				psQuote(e.Path), psQuote(e.Name), *r.Value)
		} else {
			fmt.Fprintf(&b, "Step %s { Remove-ItemProperty -Path %s -Name %s -ErrorAction SilentlyContinue }\n",
				psQuote("rollback:"+e.ID), psQuote(e.Path), psQuote(e.Name))
		}
	}
	if winOptHas(options, "power_high_performance") && snap.PowerSchemeGUID != "" {
		fmt.Fprintf(&b, "Step 'rollback:power' { powercfg /setactive %s | Out-Null; if($LASTEXITCODE -ne 0){ throw \"powercfg setactive exit $LASTEXITCODE\" } }\n", snap.PowerSchemeGUID)
	}
	if winOptHas(options, "hibernation_off") {
		onOff := "off"
		if snap.HibernateValue != nil && *snap.HibernateValue != 0 {
			onOff = "on"
		}
		fmt.Fprintf(&b, "Step 'rollback:hibernation' { powercfg /hibernate %s | Out-Null; if($LASTEXITCODE -ne 0){ throw \"powercfg hibernate exit $LASTEXITCODE\" } }\n", onOff)
	}
	for _, v := range snap.Services {
		if !v.Exists {
			continue
		}
		startType := v.StartType
		extra := ""
		if startType == "AutomaticDelayedStart" {
			startType = "Automatic"
			extra = fmt.Sprintf("; sc.exe config %s start= delayed-auto | Out-Null", v.Name)
		}
		start := ""
		if v.Status == "Running" {
			start = fmt.Sprintf("; Start-Service -Name %s -ErrorAction SilentlyContinue", v.Name)
		}
		fmt.Fprintf(&b, "Step %s { Set-Service -Name %s -StartupType %s -ErrorAction Stop%s%s }\n",
			psQuote("rollback:service:"+v.Name), psQuote(v.Name), startType, extra, start)
	}
	for _, st := range snap.Startup {
		appr := st.Scope + `:\Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
		if st.ApprovedExists && st.ApprovedB64 != "" {
			fmt.Fprintf(&b, "Step %s { $p=%s; if(-not (Test-Path $p)){ New-Item -Path $p -Force | Out-Null }; $bytes=[Convert]::FromBase64String(%s); New-ItemProperty -Path $p -Name %s -Value $bytes -PropertyType Binary -Force | Out-Null }\n",
				psQuote("rollback:startup:"+st.Scope+":"+st.Name), psQuote(appr),
				psQuote(st.ApprovedB64), psQuote(st.Name))
		} else {
			fmt.Fprintf(&b, "Step %s { Remove-ItemProperty -Path %s -Name %s -ErrorAction SilentlyContinue }\n",
				psQuote("rollback:startup:"+st.Scope+":"+st.Name), psQuote(appr), psQuote(st.Name))
		}
	}
	for _, a := range snap.Apps {
		manifest := strings.TrimSuffix(strings.ReplaceAll(a.InstallLocation, "/", `\`), `\`) + `\AppxManifest.xml`
		fmt.Fprintf(&b, "Step %s { if(Get-AppxPackage -Name %s -ErrorAction SilentlyContinue){ return }; if(-not (Test-Path %s)){ throw '原安装包已不在本机，请从 Microsoft Store 重新安装' }; Add-AppxPackage -Register %s -DisableDevelopmentMode -ErrorAction Stop }\n",
			psQuote("rollback:app:"+a.Name), psQuote(a.Name), psQuote(manifest), psQuote(manifest))
	}
	b.WriteString("[pscustomobject]@{results=@($results)} | ConvertTo-Json -Depth 5 -Compress\n")
	return b.String()
}

func parseWinOptResults(out string) ([]winOptStepResult, error) {
	i := strings.Index(out, "{")
	if i < 0 {
		return nil, fmt.Errorf("执行无 JSON 输出：%s", strings.TrimSpace(out))
	}
	var w struct {
		Results flexList[winOptStepResult] `json:"results"`
	}
	if err := json.Unmarshal([]byte(out[i:]), &w); err != nil {
		return nil, fmt.Errorf("执行结果解析失败：%v", err)
	}
	return []winOptStepResult(w.Results), nil
}

// ---- 可注入执行层（测试替换，生产跑 PowerShell）----

var (
	winOptimizeGOOS = runtime.GOOS
	winOptDetect    = runDetect
	winOptAdminOK   = switchPrivilegeOK
	winOptHasDebian = func(ctx context.Context) bool {
		_, err := findDebianBootGUID(ctx)
		return err == nil
	}
	runWinOptPS = func(ctx context.Context, script string) (string, error) {
		out, err := exec.CommandContext(ctx, "powershell",
			"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
			"-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; "+script).CombinedOutput()
		return string(out), err
	}
	winOptProbe = func(ctx context.Context, options []string) (*winOptSnapshot, error) {
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		out, err := runWinOptPS(cctx, winOptProbeScript(options))
		if err != nil && !strings.Contains(out, "{") {
			return nil, fmt.Errorf("探 Windows 当前状态失败：%v %s", err, strings.TrimSpace(out))
		}
		snap, perr := parseWinOptSnapshot(out)
		if perr != nil {
			return nil, perr
		}
		if err := validateWinOptSnapshot(snap); err != nil {
			return nil, err
		}
		return snap, nil
	}
	winOptRestorePoint = func(ctx context.Context, recordID string) error {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		script := "$ErrorActionPreference='Stop'\n" +
			"try { Enable-ComputerRestore -Drive $env:SystemDrive -ErrorAction SilentlyContinue } catch {}\n" +
			"Checkpoint-Computer -Description " + psQuote("FamilyNAS Windows 精简优化 "+recordID) +
			" -RestorePointType MODIFY_SETTINGS -ErrorAction Stop\n" +
			"[pscustomobject]@{ok=$true} | ConvertTo-Json -Compress\n"
		out, err := runWinOptPS(cctx, script)
		if err != nil {
			return fmt.Errorf("创建系统还原点失败，已中止、未做任何优化：%s", strings.TrimSpace(out))
		}
		return nil
	}
	winOptApply = func(ctx context.Context, options []string, snap *winOptSnapshot) ([]winOptStepResult, error) {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		out, err := runWinOptPS(cctx, winOptApplyScript(options, snap))
		res, perr := parseWinOptResults(out)
		if perr != nil {
			return nil, fmt.Errorf("%v（powershell err=%v）", perr, err)
		}
		return res, nil
	}
	winOptRollback = func(ctx context.Context, options []string, snap *winOptSnapshot) ([]winOptStepResult, error) {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		out, err := runWinOptPS(cctx, winOptRollbackScript(options, snap))
		res, perr := parseWinOptResults(out)
		if perr != nil {
			return nil, fmt.Errorf("%v（powershell err=%v）", perr, err)
		}
		return res, nil
	}
)

var (
	winOptMu       sync.Mutex
	winOptInFlight bool
)

func winOptTryLock() bool {
	winOptMu.Lock()
	defer winOptMu.Unlock()
	if winOptInFlight {
		return false
	}
	winOptInFlight = true
	return true
}

func winOptUnlock() {
	winOptMu.Lock()
	winOptInFlight = false
	winOptMu.Unlock()
}

// ---- plan 构建 ----

func winOptLabels(options []string) []string {
	var labels []string
	for _, id := range options {
		if o, ok := winOptOptionByID(id); ok {
			labels = append(labels, o.Label)
		}
	}
	return labels
}

func buildWinOptimizePlan(options []string, snap *winOptSnapshot) *DangerPlan {
	sum := sha256.Sum256([]byte("windows_optimize|options=" + strings.Join(options, ",") +
		"|snapshot=" + winOptSnapshotHash(snap)))
	return &DangerPlan{
		Op:            "windows_optimize",
		Device:        "windows-optimize",
		Partition:     strings.Join(options, ","),
		Reversible:    true,
		BindingSHA256: hex.EncodeToString(sum[:]),
		EraseScope:    "无擦除：保留原 Windows 与授权，只做精简优化：" + strings.Join(winOptLabels(options), "、"),
		StageNote:     "执行前先建系统还原点并保存逐项快照，还原点失败即中止；可按记录回滚。不刷第三方精简镜像、不动双系统安装。未经真机验证",
	}
}

func buildWinOptimizeRollbackPlan(rec *winOptRecord) *DangerPlan {
	sum := sha256.Sum256([]byte("windows_optimize_rollback|record=" + rec.ID +
		"|snapshot=" + rec.SnapshotHash))
	return &DangerPlan{
		Op:            "windows_optimize_rollback",
		Device:        "windows-optimize",
		Partition:     rec.ID,
		Reversible:    true,
		BindingSHA256: hex.EncodeToString(sum[:]),
		EraseScope:    "无擦除：按优化记录 " + rec.ID + " 逐项还原 Windows 设置（" + strings.Join(winOptLabels(rec.Options), "、") + "）",
		StageNote:     "回滚按执行前保存的快照还原注册表/电源/服务/自启/预装应用；预装应用原包已不在本机时需从 Microsoft Store 重装",
	}
}

// winOptPreview dry-run 给 APK/客服看的将改动摘要（只读快照推导）。
func winOptPreview(options []string, snap *winOptSnapshot) []string {
	var lines []string
	for _, id := range options {
		o, _ := winOptOptionByID(id)
		line := o.Label
		switch id {
		case "services_bloat_off":
			n := 0
			for _, v := range snap.Services {
				if v.Exists && v.StartType != "Disabled" {
					n++
				}
			}
			line += fmt.Sprintf("（当前有 %d 个白名单服务未停用）", n)
		case "startup_bloat_off":
			if len(snap.Startup) == 0 {
				line += "（未发现白名单自启项）"
			} else {
				var names []string
				for _, st := range snap.Startup {
					names = append(names, st.Name)
				}
				line += "（将关：" + strings.Join(names, "、") + "）"
			}
		case "preinstalled_apps_remove":
			if len(snap.Apps) == 0 {
				line += "（未发现白名单预装应用）"
			} else {
				var names []string
				for _, a := range snap.Apps {
					names = append(names, a.Name)
				}
				line += "（将卸：" + strings.Join(names, "、") + "）"
			}
		case "power_high_performance":
			if snap.PowerSchemeGUID == winOptHighPerfGUID {
				line += "（当前已是高性能）"
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// ---- HTTP 接口 ----

type winOptRequest struct {
	Options    []string `json:"options"`
	RecordID   string   `json:"record_id"`
	DryRun     bool     `json:"dry_run"`
	InstructID int      `json:"instruct_id"`
	PlanID     string   `json:"plan_id"`
	AckNonce   string   `json:"ack_nonce"`
}

// winOptEligibilityCheck 跑检测分级并判定达标；调用方已 guardRemote。
func winOptEligibilityCheck(ctx context.Context) (dualAdvice, bool, []string, error) {
	isWin := winOptimizeGOOS == "windows"
	adminOK, _ := winOptAdminOK(ctx)
	if !isWin {
		// 非 Windows 不跑检测，直接按未达标回原因。
		_, reasons := winOptimizeEligibility(false, false, dualAdvice{}, false)
		return dualAdvice{}, false, reasons, nil
	}
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(ctx)
	defer rcancel()
	report, err := winOptDetect(rctx)
	if err != nil && report == "" {
		return dualAdvice{}, false, nil, fmt.Errorf("硬件检测失败：%v", err)
	}
	advice := classifyDual(parseDetectReport(report))
	hasDebian := false
	if advice.Recommendation != "dual" && advice.RAMGB >= dualMinRAMGB && adminOK {
		hasDebian = winOptHasDebian(rctx)
	}
	ok, reasons := winOptimizeEligibility(isWin, adminOK, advice, hasDebian)
	return advice, ok, reasons, nil
}

// handleWindowsOptimize POST /system/windows/optimize
// {options, dry_run} → 分级达标+快照+required_plan；
// 带 instruct_id/plan_id/ack_nonce 正式执行（danger 本机确认后）。
func handleWindowsOptimize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "Windows 精简优化") {
		return
	}
	var req winOptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	options, err := validateWinOptOptions(req.Options)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error(),
			"catalog": winOptCatalog})
		return
	}
	advice, eligible, reasons, err := winOptEligibilityCheck(r.Context())
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if !eligible {
		auditDanger("windows_optimize", "", "not_eligible")
		writeJSON(w, map[string]any{"ok": false, "eligible": false,
			"error":   "未达双系统分级，不提供 Windows 精简优化：" + strings.Join(reasons, "；"),
			"reasons": reasons, "advice": advice, "catalog": winOptCatalog,
			"current_system": currentSystem()})
		return
	}
	pctx, pcancel := remoteContext(r.Context())
	snap, err := winOptProbe(pctx, options)
	pcancel()
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "eligible": true,
			"error": err.Error(), "advice": advice})
		return
	}
	if winOptHas(options, "power_high_performance") && snap.PowerSchemeGUID == "" {
		// 探不到原电源计划就改了高性能，回滚无从恢复：fail-closed。
		writeJSON(w, map[string]any{"ok": false, "eligible": true,
			"error": "探不到当前电源计划 GUID，无法保证可回滚，已拒绝执行电源优化项", "advice": advice})
		return
	}
	plan := buildWinOptimizePlan(options, snap)
	preview := winOptPreview(options, snap)
	if req.DryRun {
		writeJSON(w, map[string]any{"ok": true, "dry_run": true,
			"eligible": true, "advice": advice, "options": options,
			"preview": preview, "required_plan": plan, "plan_id": plan.planID(),
			"note": "dry-run 未做任何改动；正式执行前需把 required_plan 以 {danger:true, plan:required_plan} 推送 /phone/instruct 并在小主机本机确认"})
		return
	}
	if busy := switchBusy(false); busy != "" {
		writeJSON(w, map[string]any{"ok": false, "error": busy,
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if req.PlanID != plan.planID() {
		auditDanger("windows_optimize", req.PlanID, "plan_mismatch")
		writeJSON(w, map[string]any{"ok": false,
			"error":         "plan_id 与本次所选项/当前状态快照不匹配（状态已变化需重新确认）：请先 dry_run 拿 required_plan，推送确认后带 instruct_id/plan_id/ack_nonce 重试",
			"required_plan": plan, "plan_id": plan.planID(), "preview": preview})
		return
	}
	if !winOptTryLock() {
		writeJSON(w, map[string]any{"ok": false, "error": "Windows 精简优化/回滚进行中"})
		return
	}
	defer winOptUnlock()
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	if rctx.Err() != nil || !remoteIsEnabled() {
		auditDanger("windows_optimize", req.PlanID, "paused_rejected")
		writeJSON(w, map[string]any{"ok": false, "error": "remote control paused by customer"})
		return
	}
	if !consumePlanConfirmationForInstruct(req.InstructID, req.PlanID, req.AckNonce, plan.Device) {
		writeJSON(w, map[string]any{"ok": false,
			"error":         "danger 结构化 plan 确认未匹配或已过期/已使用：请先 dry_run 拿 required_plan，推送确认后带 instruct_id/plan_id/ack_nonce 重试",
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if rctx.Err() != nil || !remoteIsEnabled() {
		auditDanger("windows_optimize", req.PlanID, "paused_after_consume")
		writeJSON(w, map[string]any{"ok": false,
			"error": "remote control paused by customer（确认已消费、未做任何优化，请恢复后重新推送确认）"})
		return
	}
	// 记录先落盘（快照+计划），再建还原点；还原点失败中止，
	// 记录标 failed 保留审计，一样都不改。
	rb := make([]byte, 4)
	_, _ = rand.Read(rb)
	rec := &winOptRecord{
		ID:           time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(rb),
		CreatedAt:    time.Now().Format(time.RFC3339),
		Options:      options,
		Snapshot:     snap,
		SnapshotHash: winOptSnapshotHash(snap),
		PlanID:       plan.planID(),
		Status:       "applying",
	}
	if err := saveWinOptRecord(rec); err != nil {
		auditDanger("windows_optimize", req.PlanID, "record_save_failed")
		writeJSON(w, map[string]any{"ok": false,
			"error": "保存优化记录失败，已中止、未做任何优化：" + err.Error()})
		return
	}
	if err := winOptRestorePoint(rctx, rec.ID); err != nil {
		rec.Status = "failed"
		rec.RestorePoint = "failed: " + err.Error()
		if err := saveWinOptRecord(rec); err != nil {
			log.Printf("saveWinOptRecord failed (%s): %v", rec.ID, err)
		}
		auditDanger("windows_optimize", req.PlanID, "restore_point_failed")
		writeJSON(w, map[string]any{"ok": false, "record_id": rec.ID,
			"error": err.Error()})
		return
	}
	rec.RestorePoint = "created"
	if err := saveWinOptRecord(rec); err != nil {
		log.Printf("saveWinOptRecord failed (%s): %v", rec.ID, err)
	}
	results, err := winOptApply(rctx, options, snap)
	if err != nil {
		rec.Status = "partial"
		if serr := saveWinOptRecord(rec); serr != nil {
			log.Printf("saveWinOptRecord failed (%s): %v", rec.ID, serr)
		}
		auditDanger("windows_optimize", req.PlanID, "apply_error")
		writeJSON(w, map[string]any{"ok": false, "record_id": rec.ID,
			"error":  "优化执行异常（可能已部分生效，可按记录回滚）：" + err.Error(),
			"record": winOptRecordSummary(rec)})
		return
	}
	failed := 0
	for _, s := range results {
		if !s.OK {
			failed++
		}
	}
	rec.Results = results
	if failed == 0 {
		rec.Status = "applied"
	} else if failed == len(results) {
		rec.Status = "failed"
	} else {
		rec.Status = "partial"
	}
	if err := saveWinOptRecord(rec); err != nil {
		log.Printf("saveWinOptRecord failed (%s): %v", rec.ID, err)
	}
	auditDanger("windows_optimize", req.PlanID, "applied:"+rec.Status)
	writeJSON(w, map[string]any{"ok": failed == 0, "record_id": rec.ID,
		"status": rec.Status, "results": results, "preview": preview,
		"record":  winOptRecordSummary(rec),
		"message": "Windows 精简优化已执行（还原点已建、记录可回滚）；部分项可能需重启后完全生效"})
}

// handleWindowsOptimizeRollback POST /system/windows/optimize/rollback
// {record_id, dry_run} → required_plan；确认后按快照逐项还原。
// 回滚不要求仍达双系统分级（装完 Debian 后空闲变少也要能回滚），
// 但仍要求 Windows+管理员+未暂停+danger 本机确认。
func handleWindowsOptimizeRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !guardRemote(w, "回滚 Windows 精简优化") {
		return
	}
	var req winOptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if winOptimizeGOOS != "windows" {
		writeJSON(w, map[string]any{"ok": false,
			"error": "当前不是 Windows 系统，无法回滚 Windows 精简优化"})
		return
	}
	if ok, why := winOptAdminOK(r.Context()); !ok {
		writeJSON(w, map[string]any{"ok": false, "error": "权限不足：" + why})
		return
	}
	rec, err := loadWinOptRecord(strings.TrimSpace(req.RecordID))
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if rec.Status == "rolled_back" {
		writeJSON(w, map[string]any{"ok": false, "error": "该记录已回滚",
			"record": winOptRecordSummary(rec)})
		return
	}
	if rec.Status != "applied" && rec.Status != "partial" &&
		rec.Status != "rollback_partial" && rec.Status != "applying" {
		writeJSON(w, map[string]any{"ok": false,
			"error":  "该记录状态 " + rec.Status + " 无可回滚的已生效优化",
			"record": winOptRecordSummary(rec)})
		return
	}
	plan := buildWinOptimizeRollbackPlan(rec)
	if req.DryRun {
		writeJSON(w, map[string]any{"ok": true, "dry_run": true,
			"record": winOptRecordSummary(rec),
			"preview": []string{"按记录 " + rec.ID + " 还原：" +
				strings.Join(winOptLabels(rec.Options), "、")},
			"required_plan": plan, "plan_id": plan.planID(),
			"note": "dry-run 未做任何改动；正式回滚需推送 required_plan 并在小主机本机确认"})
		return
	}
	if busy := switchBusy(false); busy != "" {
		writeJSON(w, map[string]any{"ok": false, "error": busy,
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if req.PlanID != plan.planID() {
		auditDanger("windows_optimize_rollback", req.PlanID, "plan_mismatch")
		writeJSON(w, map[string]any{"ok": false,
			"error":         "plan_id 与回滚记录不匹配：请先 dry_run 拿 required_plan，推送确认后重试",
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if !winOptTryLock() {
		writeJSON(w, map[string]any{"ok": false, "error": "Windows 精简优化/回滚进行中"})
		return
	}
	defer winOptUnlock()
	defer beginRemoteOp()()
	rctx, rcancel := remoteContext(r.Context())
	defer rcancel()
	if rctx.Err() != nil || !remoteIsEnabled() {
		writeJSON(w, map[string]any{"ok": false, "error": "remote control paused by customer"})
		return
	}
	if !consumePlanConfirmationForInstruct(req.InstructID, req.PlanID, req.AckNonce, plan.Device) {
		writeJSON(w, map[string]any{"ok": false,
			"error":         "danger 结构化 plan 确认未匹配或已过期/已使用：请先 dry_run 拿 required_plan，推送确认后重试",
			"required_plan": plan, "plan_id": plan.planID()})
		return
	}
	if rctx.Err() != nil || !remoteIsEnabled() {
		writeJSON(w, map[string]any{"ok": false,
			"error": "remote control paused by customer（确认已消费、未回滚，请恢复后重新推送确认）"})
		return
	}
	results, err := winOptRollback(rctx, rec.Options, rec.Snapshot)
	if err != nil {
		auditDanger("windows_optimize_rollback", req.PlanID, "rollback_error")
		writeJSON(w, map[string]any{"ok": false, "record_id": rec.ID,
			"error": "回滚执行异常（可重试回滚，或用系统还原点还原）：" + err.Error()})
		return
	}
	failed := 0
	for _, s := range results {
		if !s.OK {
			failed++
		}
	}
	rec.RollbackResults = results
	rec.RolledBackAt = time.Now().Format(time.RFC3339)
	if failed == 0 {
		rec.Status = "rolled_back"
	} else {
		rec.Status = "rollback_partial"
	}
	if err := saveWinOptRecord(rec); err != nil {
		log.Printf("saveWinOptRecord failed (%s): %v", rec.ID, err)
	}
	auditDanger("windows_optimize_rollback", req.PlanID, rec.Status)
	writeJSON(w, map[string]any{"ok": failed == 0, "record_id": rec.ID,
		"status": rec.Status, "results": results,
		"record":  winOptRecordSummary(rec),
		"message": "Windows 精简优化已按记录回滚；部分项可能需重启后完全生效"})
}

// winOptimizeStatusSummary 状态摘要：目录+最近记录；带 advice 时
// 附分级达标判定。暂停时只回最小信息（不回记录细节）。
func winOptimizeStatusSummary(advice *dualAdvice, paused bool) map[string]any {
	out := map[string]any{
		"available":      winOptimizeGOOS == "windows",
		"current_system": currentSystem(),
		"note":           "保留原 Windows 与授权的精简优化（不刷第三方精简镜像）；双系统分级达标才提供，执行前建还原点+保存快照、可回滚，未经真机验证",
	}
	if paused {
		out["paused"] = true
		return out
	}
	out["catalog"] = winOptCatalog
	if rec := latestWinOptRecord(); rec != nil {
		out["last_record"] = winOptRecordSummary(rec)
	}
	if advice != nil {
		adminOK, _ := winOptAdminOK(context.Background())
		hasDebian := false
		if advice.Recommendation != "dual" && advice.RAMGB >= dualMinRAMGB &&
			adminOK && winOptimizeGOOS == "windows" {
			hasDebian = winOptHasDebian(context.Background())
		}
		ok, reasons := winOptimizeEligibility(
			winOptimizeGOOS == "windows", adminOK, *advice, hasDebian)
		out["eligible"] = ok
		out["reasons"] = reasons
		out["advice"] = *advice
	}
	return out
}

// handleWindowsOptimizeStatus GET /system/windows/optimize/status
// ?detect=1 跑检测分级判定达标；默认只回目录+最近记录（APK 轮询）。
func handleWindowsOptimizeStatus(w http.ResponseWriter, r *http.Request) {
	if !tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !remoteIsEnabled() {
		writeJSON(w, winOptimizeStatusSummary(nil, true))
		return
	}
	if r.URL.Query().Get("detect") == "1" {
		advice, eligible, reasons, err := winOptEligibilityCheck(r.Context())
		out := winOptimizeStatusSummary(&advice, false)
		out["eligible"] = eligible
		out["reasons"] = reasons
		if err != nil {
			out["detect_error"] = err.Error()
		}
		writeJSON(w, out)
		return
	}
	writeJSON(w, winOptimizeStatusSummary(nil, false))
}
