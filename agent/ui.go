package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// UI 状态被 main 写入、HTTP handler 并发读取，统一用 uiMu 保护。
var uiMu sync.RWMutex
var uiStatus = "正在连接，请稍候…"
var uiHostname, uiToken, uiIPs string
var uiNeedActivation bool
var uiToolsWarning string
var uiAdminWarning string
var uiFailed bool
var activationCh = make(chan tailscaleConfig, 1)

// retryCh：连接失败时客户点“重新连接”触发 main 重试（无缓冲，未在等待时点击直接丢弃）。
var retryCh = make(chan struct{})

func setUIStatus(s string) { uiMu.Lock(); uiStatus = s; uiMu.Unlock() }

// setUIRetry 重连开始时清零失败标记，避免按钮在重连期间反复出现。
func setUIRetry() {
	uiMu.Lock()
	uiStatus, uiFailed = "正在重新连接，请稍候…", false
	uiMu.Unlock()
}
func setUIFailed(status string) {
	uiMu.Lock()
	uiStatus, uiFailed = status, true
	uiMu.Unlock()
}
func setUIConnected(ips string) {
	uiMu.Lock()
	uiIPs, uiStatus, uiFailed = ips, "已连接成功！", false
	uiMu.Unlock()
}
func setUINeedActivation(need bool, status string) {
	uiMu.Lock()
	uiNeedActivation = need
	if status != "" {
		uiStatus = status
	}
	uiMu.Unlock()
}
func setUIIdentity(hostname, tok string) {
	uiMu.Lock()
	uiHostname, uiToken = hostname, tok
	uiMu.Unlock()
}
func setUIToolsWarning(s string) { uiMu.Lock(); uiToolsWarning = s; uiMu.Unlock() }

type uiSnapshot struct {
	Status, Hostname, Token, IPs, ToolsWarning, AdminWarning string
	NeedActivation, Failed                                   bool
}

func snapshotUI() uiSnapshot {
	uiMu.RLock()
	defer uiMu.RUnlock()
	return uiSnapshot{uiStatus, uiHostname, uiToken, uiIPs, uiToolsWarning, uiAdminWarning, uiNeedActivation, uiFailed}
}

// checkAdminWarning 启动时检测 Windows 管理员权限，非管理员在界面红框提示。
func checkAdminWarning() {
	if runtime.GOOS != "windows" {
		return
	}
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
		"([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)").Output()
	if err == nil && strings.TrimSpace(string(out)) == "False" {
		uiMu.Lock()
		uiAdminWarning = "当前不是管理员权限，硬件检测可能不准确、后续安装也需要管理员权限。请关闭程序，右键本程序 → 以管理员身份运行。"
		uiMu.Unlock()
	}
}

// buildInjectedWarning 构建内置机密时的如实说明：保存配置不覆盖内置
// 机密（现行写死行为保留），界面与接口响应共用同一句，避免误导。
const buildInjectedWarning = "本程序构建时已内置组网机密，启动后自动加入预置组网；管理员选项保存的机密不会覆盖内置机密。"

// networkingNoticeHTML 管理员选项上方的组网说明，按是否有构建注入
// 如实二选一：有注入就明说内置优先，无注入才说客户自己注册配置。
func networkingNoticeHTML() string {
	if buildAuthKey != "" {
		return `<p class="tip">` + buildInjectedWarning +
			`下面保存的机密只会保存在本机，当前不会生效；如需换网，请联系客服更换程序版本。</p>`
	}
	return `<p class="tip">组网由你自己注册配置：到 tailscale.com 注册账号，在后台 Settings → Keys 生成 auth key（机密），或粘贴 HC2: 授权码，到下面保存（HC2 多为一次性码，只能用在一台设备）。控制面地址留空用 Tailscale 官方；自建 Headscale 才填 https 地址。机密只保存在本机，不会显示明文。</p>`
}

// lanPlaintextWarningHTML 局域网明文风险提示：聊天/发现走局域网
// 明文 HTTP，同网段设备可窃听，绝不能把端口转发到公网。
const lanPlaintextWarningHTML = `<p class="tip">注意：局域网连接（8766/8768 端口）是明文 HTTP，同一 Wi-Fi/网段的其他设备可能窃听或冒充。请勿把这些端口转发到公网，开放（无密码）Wi-Fi 下慎用；能用组网连接时优先用组网。</p>`

var uiLn net.Listener
var uiPort = "18080"

func setUIPort(p string) {
	if p != "" {
		uiPort = p
	}
}

// waitForRetry 连接失败后等待重试：Windows 等客户点“重新连接”；
// 安卓/Linux 无人值守，10 秒后自动重试（期间点按钮也可立即重试），进程不退出、本地 UI 保持可用。
func waitForRetry() {
	if runtime.GOOS == "windows" {
		<-retryCh
	} else {
		select {
		case <-retryCh:
		case <-time.After(10 * time.Second):
		}
	}
	setUIRetry()
}

// uiGuard 本地 UI 防 CSRF / DNS rebinding：
//   - Host 必须是回环地址（127.0.0.1/localhost/::1）且端口为 UI 端口，
//     恶意域名解析到 127.0.0.1 时 Host 不符直接拒绝（防读配对码）。
//   - Origin 存在时必须与 Host 同源（浏览器跨站 POST 必带 Origin，
//     本地页面 fetch 同源、APK 原生请求无 Origin 不受影响）。
//   - 状态变更请求另查 Sec-Fetch-Site / Referer，跨站一律拒绝。
func uiGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil {
			host, port = strings.Trim(r.Host, "[]"), ""
		}
		host = strings.ToLower(host)
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if port != "" && port != uiPort && port != "18080" && port != "18081" && port != "18082" && port != "18083" {
			http.Error(w, "forbidden port", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Scheme != "http" || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
				http.Error(w, "forbidden fetch site", http.StatusForbidden)
				return
			}
			if r.Header.Get("Origin") == "" {
				if ref := r.Header.Get("Referer"); ref != "" {
					u, err := url.Parse(ref)
					if err != nil || !strings.EqualFold(u.Host, r.Host) {
						http.Error(w, "forbidden referer", http.StatusForbidden)
						return
					}
				}
			}
		}

		// 本地 UI 鉴权：本机其他进程/用户无令牌不能读配对码、ack danger
		// 或改配置。令牌每进程随机生成、写状态目录 ui-token(0600)；
		// 浏览器由程序带 ?t= 打开后种 HttpOnly cookie，APK 读令牌文件带头。
		// /healthz 无机密（只报 ok/已入网/尾网 IP），供 firstboot/
		// health-check 脚本裸 curl 探活，免 UI 令牌；Host 校验仍生效。
		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		if uiAuthToken != "" && !uiAuthed(r) {
			if q := r.URL.Query().Get("t"); q != "" && constantTimeEqual(q, uiAuthToken) {
				http.SetCookie(w, &http.Cookie{Name: "ui_token", Value: uiAuthToken,
					Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			} else {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, "<h2>请从程序重新打开界面</h2><p>直接输入网址打开的页面没有访问令牌。双击程序（或重新运行）会自动打开带令牌的界面。</p>")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// uiAuthToken 本地 UI 访问令牌（每进程随机，见 uiGuard）。
var uiAuthToken string

func uiAuthed(r *http.Request) bool {
	if h := r.Header.Get("X-UI-Token"); h != "" && constantTimeEqual(h, uiAuthToken) {
		return true
	}
	if c, err := r.Cookie("ui_token"); err == nil && constantTimeEqual(c.Value, uiAuthToken) {
		return true
	}
	return false
}

func initUIAuth(stateDir string) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return
	}
	uiAuthToken = hex.EncodeToString(b)
	if stateDir != "" {
		_ = os.MkdirAll(stateDir, 0o700)
		_ = os.WriteFile(filepath.Join(stateDir, "ui-token"), []byte(uiAuthToken), 0o600)
	}
}

// readUITokenFile 供单实例探活/打开已有界面时读已有进程的令牌。
func readUITokenFile(stateDir string) string {
	b, err := os.ReadFile(filepath.Join(stateDir, "ui-token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func startUI() {
	initUIAuth(cfgDir)
	checkAdminWarning() // 同步执行，首屏即显示管理员警告
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		snap := snapshotUI()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>家庭 NAS 安装助手</title>
<style>body{font-family:sans-serif;max-width:560px;margin:60px auto;padding:0 20px;text-align:center;color:#222}
.code{font-size:24px;font-weight:bold;background:#f0f0f0;padding:16px;border-radius:12px;word-break:break-all}
button{font-size:18px;padding:12px 32px;border-radius:10px;cursor:pointer}
textarea{width:100%%;height:110px;font-size:15px;padding:10px;border-radius:10px;box-sizing:border-box}
.tip{color:#666;font-size:14px;line-height:1.6}
.warn{color:#b00020;background:#fdecea;padding:14px;border-radius:12px;font-size:16px;line-height:1.6}
.badge{font-size:22px;font-weight:bold;padding:12px 16px;border-radius:12px;margin:14px 0;background:#f5f5f5;color:#555}</style></head><body>
<h1>家庭 NAS 安装助手</h1><div id="connState" class="badge">未连接</div><p id="status">%s</p>`, html.EscapeString(snap.Status))
		if snap.ToolsWarning != "" {
			fmt.Fprintf(w, `<p class="warn">%s</p>`, html.EscapeString(snap.ToolsWarning))
		}
		fmt.Fprintf(w, `<div class="warn" id="adminWarn" style="display:%s"><span id="adminWarnText">%s</span><p style="margin:10px 0 0"><button onclick="relaunchAdmin(this)" style="background:#b00020;color:#fff;border:0;font-size:16px;padding:10px 22px">一键以管理员身份重启</button></p></div>`,
			map[bool]string{true: "block", false: "none"}[snap.AdminWarning != ""], html.EscapeString(snap.AdminWarning))
		if snap.NeedActivation {
			fmt.Fprintf(w, `<p>首次配置码（在手机管理员选项填写）：</p><div class="code">%s</div>`, html.EscapeString(currentSetupCode()))
			if buildAuthKey != "" {
				fmt.Fprint(w, `<p>还没连上组网。本程序已内置组网机密，请检查网络后点“重新连接”；仍连不上请联系客服。</p>`)
			} else {
				fmt.Fprint(w, `<p>还没配置组网。请先自己注册 Tailscale，在下面管理员选项里填你自己的机密（auth key）。</p>
<p class="tip">我们不提供组网账号：网络是你自己的，客服只能在你开启远程协助时连接。</p>`)
			}
			fmt.Fprint(w, `<p class="tip">首次配置码只填在你自己的手机上，不要发给陌生人。</p>`+lanPlaintextWarningHTML)
		} else if snap.Token != "" {
			fmt.Fprintf(w, `<p>把下面的配对码发给客服：</p><div class="code" id="code">%s<br>%s</div>
<p><button onclick="copyCode(this)">复制配对码</button></p>
<p class="tip">客服检测完成后，会通过弹窗通知你确认安装。安装会清空硬盘，请提前备份重要文件。<br>请保持这个窗口和程序开着，不要关闭。</p>
<p class="tip" id="flow">流程：正在连接客服…</p>`, html.EscapeString(snap.Hostname), html.EscapeString(snap.Token))
			fmt.Fprint(w, lanPlaintextWarningHTML)
		}
		fmt.Fprint(w, `<hr style="margin:28px 0;border:0;border-top:1px solid #ddd">
<p><button id="remoteBtn" onclick="toggleRemote()">暂停远程控制</button></p>
<p><button id="reconnectBtn" onclick="reconnect()" style="display:none;background:#07c160;color:#fff;border:0">重新连接</button>
<button id="exitBtn" onclick="exitProgram()">退出程序</button></p>
<p class="tip">暂停后客服无法远程操作这台电脑，恢复后才能继续。</p>
<p class="tip" id="download"></p>
<p class="tip" id="debian"></p>
<div style="text-align:left">
<p style="font-weight:bold">管理员选项</p>
`+networkingNoticeHTML()+lanPlaintextWarningHTML+`
<p><input id="authKey" type="password" placeholder="粘贴 Tailscale 机密 tskey-auth-... 或 HC2: 授权码" style="width:100%;padding:12px;border-radius:10px;box-sizing:border-box;font-size:15px"></p>
<p><input id="controlUrl" placeholder="控制面地址（可留空）https://..." style="width:100%;padding:12px;border-radius:10px;box-sizing:border-box;font-size:15px"></p>
<p><button onclick="saveAdmin(this)">保存组网配置</button></p>
<p class="tip" id="adminState"></p>
<p style="font-weight:bold">Windows 精简优化（双系统达标时）</p>
<p class="tip">小主机性能达标刷双系统时，保留的 Windows 可以做精简优化：关快速启动/非必需自启/后台应用/小组件、电源高性能、停用非必需服务、卸载预装推广应用等。保留原 Windows 与授权，不刷第三方精简镜像；执行前先建系统还原点并保存快照，可按记录回滚，还原点建不成就中止。需客服或手机 APK 发起、并在本机弹窗确认后才执行；暂停远程控制时不能执行。未经真机验证。</p>
<p class="tip" id="winOptState"></p>
<p style="font-weight:bold">客服远程协助</p>
<p class="tip">开启后，客服凭配对码经组网远程检测硬件、弹窗让你确认、协助安装；关闭后客服无法远程操作（聊天和文件不受影响）。危险操作仍需你在弹窗里勾选确认。随时可关。</p>
<p><button id="assistBtn" onclick="toggleAssist()">关闭远程协助</button></p>
</div>
<div style="text-align:left"><p style="font-weight:bold">最近操作记录</p><ul id="ops" style="color:#555;font-size:14px;line-height:1.7;padding-left:20px"></ul></div>`)
		fmt.Fprintf(w, `<p class="tip">版本 %s</p>
<div id="mask" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.55);z-index:99">
<div id="mbox" style="background:#fff;max-width:480px;margin:18vh auto;padding:28px;border-radius:16px;text-align:center">
<h2 id="mt"></h2><p id="mb" style="font-size:19px;line-height:1.7;white-space:pre-line"></p>
<p id="mcheckWrap" style="display:none;font-size:17px"><label><input type="checkbox" id="mcheck" onchange="updateDangerBtn()"> 我已知晓风险并已做好备份</label></p>
<button id="mok" style="font-size:19px;padding:14px 44px;border-radius:10px;background:#07c160;color:#fff;border:0;cursor:pointer"></button>
<button id="mreject" style="font-size:17px;padding:12px 30px;border-radius:10px;background:#fff;color:#b00020;border:2px solid #b00020;cursor:pointer;margin-left:10px">拒绝</button>
</div></div>
<script>
let shownId=0, wasActivation=%v, exited=false;
async function copyCode(btn){
 const text=document.getElementById('code').innerText;
 try{ await navigator.clipboard.writeText(text); btn.innerText='已复制，发给客服即可'; setTimeout(()=>{ btn.innerText='复制配对码'; },3000); return; }catch(e){}
 const ta=document.createElement('textarea'); ta.value=text; ta.style.position='fixed'; ta.style.opacity='0';
 document.body.appendChild(ta); ta.select();
 let ok=false; try{ ok=document.execCommand('copy'); }catch(e){}
 document.body.removeChild(ta);
 btn.innerText=ok?'已复制，发给客服即可':'复制失败，请长按选中配对码手动复制';
 if(ok) setTimeout(()=>{ btn.innerText='复制配对码'; },3000);
}
function applyRemote(enabled){
 const rb=document.getElementById('remoteBtn');
 if(rb){ rb.innerText=enabled?'暂停远程控制':'恢复远程控制'; const ab=document.getElementById('assistBtn'); if(ab) ab.innerText=enabled?'关闭远程协助':'开启远程协助'; rb.style.background=enabled?'':'#b00020'; rb.style.color=enabled?'':'#fff'; }
}
async function saveAdmin(btn){
 btn.disabled=true;
 try{
  const r=await (await fetch('/admin/config',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({auth_key:document.getElementById('authKey').value,control_url:document.getElementById('controlUrl').value})})).json();
  document.getElementById('adminState').innerText=r.ok?('已保存'+(r.warning?('。'+r.warning):(r.restart_required?'，重启程序后生效':'，正在连接…'))):('保存失败：'+(r.error||''));
  if(r.ok) document.getElementById('authKey').value='';
 }catch(e){ document.getElementById('adminState').innerText='保存失败，请先启动程序'; }
 btn.disabled=false;
}
async function toggleAssist(){
 const ab=document.getElementById('assistBtn');
 if(ab) ab.disabled=true;
 try{
  const s=await (await fetch('/uistatus')).json();
  const r=await (await fetch('/admin/remote',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({enabled:!s.remote_enabled})})).json();
  if(r && typeof r.remote_enabled==='boolean') applyRemote(r.remote_enabled);
 }catch(e){}
 if(ab) ab.disabled=false;
}
async function toggleRemote(){
 const rb=document.getElementById('remoteBtn');
 if(rb) rb.disabled=true;
 try{
  const s=await (await fetch('/remote/toggle',{method:'POST'})).json();
  applyRemote(s.remote_enabled);
 }catch(e){}
 if(rb) rb.disabled=false;
}
async function reconnect(){
 const b=document.getElementById('reconnectBtn'); b.disabled=true; b.innerText='正在重新连接…';
 try{ await fetch('/reconnect',{method:'POST'}); }catch(e){}
 setTimeout(()=>{ b.disabled=false; b.innerText='重新连接'; },3000);
}
async function relaunchAdmin(btn){
 btn.disabled=true; btn.innerText='请在弹出的系统窗口点“是”…';
 try{
  const r=await (await fetch('/relaunch-admin',{method:'POST'})).json();
  if(r.ok){ exited=true; document.body.innerHTML='<h1>正在以管理员身份重启…</h1><p>请在新弹出的系统提示中点“是”，新页面会自动打开，可以关闭这个页面了。</p>'; return; }
  btn.innerText='提权已取消或失败，可点此重试';
 }catch(e){ btn.innerText='请求失败，可点此重试'; }
 setTimeout(()=>{ btn.disabled=false; btn.innerText='一键以管理员身份重启'; },2500);
}
async function exitProgram(){
 if(!confirm('确定要退出程序吗？退出后客服将无法远程操作。')) return;
 exited=true;
 try{ await fetch('/exit',{method:'POST'}); }catch(e){}
 document.body.innerHTML='<h1>程序已退出</h1><p>可以关闭这个页面了。需要时重新双击程序即可。</p>';
}
let dangerConfirm='', dangerLeft=0, dangerTimer=null;
function updateDangerBtn(){
 const ok=document.getElementById('mok');
 const checked=document.getElementById('mcheck').checked;
 ok.disabled=!(dangerLeft<=0 && checked);
 ok.innerText=dangerLeft>0 ? dangerConfirm+'（'+dangerLeft+'）' : dangerConfirm;
 ok.style.opacity=ok.disabled?'0.5':'1';
}
async function poll(){
 if(exited) return;
 try{
  const s=await (await fetch('/uistatus')).json();
  document.getElementById('status').innerText=s.status;
  applyRemote(s.remote_enabled);
  const aw=document.getElementById('adminWarn'), awt=document.getElementById('adminWarnText');
  if(aw && s.admin_warning){ if(awt) awt.innerText=s.admin_warning; aw.style.display='block'; }
  const rc=document.getElementById('reconnectBtn');
  if(rc) rc.style.display=s.failed?'':'none';
  const cs=document.getElementById('connState');
  if(cs){
    if(s.failed){ cs.innerText='未连接'; cs.style.background='#fdecea'; cs.style.color='#b00020'; }
    else if(!s.remote_enabled){ cs.innerText='已暂停远程控制'; cs.style.background='#fdecea'; cs.style.color='#b00020'; }
    else if(s.status && s.status.indexOf('成功')>=0){
      if(s.remote_busy){ cs.innerText='客服操作中…'; cs.style.background='#e8f4fd'; cs.style.color='#0b57d0'; }
      else{ cs.innerText='已连接客服'; cs.style.background='#e6f4ea'; cs.style.color='#137333'; }
    }else{ cs.innerText='未连接'; cs.style.background='#fff4e5'; cs.style.color='#b06000'; }
  }
  const fl=document.getElementById('flow');
  if(fl){
    if(s.failed) fl.innerText='流程：连接中断或失败，请检查网络后点“重新连接”';
    else if(!s.remote_enabled) fl.innerText='流程：已暂停远程控制（点击“恢复远程控制”后继续）';
    else if(s.status && s.status.indexOf('成功')>=0) fl.innerText='流程：① 已连接客服 → ② 等待客服检测与操作 → ③ 按弹窗确认';
    else fl.innerText='流程：正在连接客服…';
  }
  const ul=document.getElementById('ops');
  if(ul && s.ops){ ul.innerHTML=''; s.ops.forEach(function(o){ const li=document.createElement('li'); li.innerText=o; ul.appendChild(li); }); }
  const dl=document.getElementById('download');
  if(dl && s.download && s.download.state && s.download.state!=='idle'){
    const mb=(s.download.downloaded/1048576).toFixed(1);
    if(s.download.state==='running'){
      dl.innerText = s.download.total>0 ? '正在下载文件：'+s.download.percent+'%%（'+mb+' / '+(s.download.total/1048576).toFixed(1)+' MB）' : '正在下载文件：已下载 '+mb+' MB';
    }else if(s.download.state==='done'){
      dl.innerText = '文件下载完成（'+mb+' MB）';
    }else if(s.download.state==='cancelled'){
      dl.innerText = '文件下载已取消'+(s.download.error?'（'+s.download.error+'）':'');
    }else{
      dl.innerText = '文件下载失败：'+(s.download.error||'');
    }
  }
  const db=document.getElementById('debian');
  if(db){
    if(s.debian && s.debian.state && s.debian.state!=='idle'){
      let txt='系统安装进度：'+(s.debian.message||s.debian.state);
      if(s.debian.state==='downloading' && s.debian.downloaded>0){
        const mb=(s.debian.downloaded/1048576).toFixed(1);
        txt += s.debian.total>0 ? '（'+s.debian.percent+'%% · '+mb+' / '+(s.debian.total/1048576).toFixed(1)+' MB）' : '（已下载 '+mb+' MB）';
      }
      db.innerText=txt;
      db.style.color=(s.debian.state==='blocked'||s.debian.state==='error'||s.debian.state==='cancelled')?'#b00020':(s.debian.state==='staged'||s.debian.state==='dry_run_ok'?'#137333':'#0b57d0');
    }else{
      db.innerText='';
    }
  }
  const wo=document.getElementById('winOptState');
  if(wo && s.windows_optimize){
    const w=s.windows_optimize;
    if(w.paused) wo.innerText='当前已暂停远程控制，精简优化不能执行。';
    else if(!w.available) wo.innerText='当前不是 Windows 系统，精简优化只作用于保留的 Windows。';
    else if(w.last_record) wo.innerText='最近一次优化记录：'+w.last_record.id+'（'+w.last_record.status+'）'+(w.last_record.can_rollback?'，可由客服/APK 发起回滚（需本机确认）':'');
    else wo.innerText='尚无优化记录。双系统检测分级达标后，客服/APK 可发起，执行前会在本机弹窗让你确认。';
  }
  if(wasActivation && !s.need_activation){ location.reload(); return; }
  const d=await (await fetch('/instruct')).json();
  if((d.expired || d.rejected || d.acked) && d.id===shownId){ document.getElementById('mask').style.display='none'; }
  if(d.id>shownId && !d.acked && !d.expired && !d.rejected){
    if(dangerTimer){ clearInterval(dangerTimer); dangerTimer=null; }
    shownId=d.id;
    document.getElementById('mt').innerText=d.title;
    document.getElementById('mb').innerText=d.body;
    document.getElementById('mok').innerText=d.confirm;
    const box=document.getElementById('mbox'), ok=document.getElementById('mok'), mt=document.getElementById('mt');
    if(d.danger){
      box.style.border='5px solid #b00020'; mt.style.color='#b00020';
      mt.innerText='【重要】'+d.title; ok.style.background='#b00020';
      document.getElementById('mcheckWrap').style.display='block';
      document.getElementById('mcheck').checked=false;
      document.getElementById('mreject').innerText='拒绝执行';
      dangerConfirm=d.confirm; dangerLeft=5; updateDangerBtn();
      clearInterval(dangerTimer);
      dangerTimer=setInterval(()=>{ dangerLeft--; if(dangerLeft<=0) clearInterval(dangerTimer); updateDangerBtn(); },1000);
    }else{
      dangerLeft=0;
      document.getElementById('mreject').innerText='暂不处理';
      box.style.border=''; mt.style.color=''; ok.style.background='#07c160';
      document.getElementById('mcheckWrap').style.display='none';
      ok.disabled=false; ok.style.opacity='1';
    }
    document.getElementById('mask').style.display='block';
  }
 }catch(e){}
 setTimeout(poll,2000);
}
document.getElementById('mok').onclick=async()=>{
 if(dangerTimer){ clearInterval(dangerTimer); dangerTimer=null; }
 dangerLeft=0;
 await fetch('/instruct/ack',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({id:shownId})});
 document.getElementById('mask').style.display='none';
};
document.getElementById('mreject').onclick=async()=>{
 if(dangerTimer){ clearInterval(dangerTimer); dangerTimer=null; }
 dangerLeft=0;
 await fetch('/instruct/reject',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({id:shownId})});
 document.getElementById('mask').style.display='none';
};
poll();
</script></body></html>`, displayVersion(), snap.NeedActivation)
	})
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/uistatus", func(w http.ResponseWriter, r *http.Request) {
		go refreshPeers()
		snap := snapshotUI()
		writeJSON(w, map[string]any{"status": snap.Status, "need_activation": snap.NeedActivation, "hostname": snap.Hostname, "token": snap.Token, "remote_enabled": remoteIsEnabled(), "remote_busy": isRemoteBusy(), "ops": recentOps(), "failed": snap.Failed, "admin_warning": snap.AdminWarning, "download": downloadStatus(), "debian": getDebianState(), "version": displayVersion(), "admin": adminStatus(), "windows_optimize": winOptimizeStatusSummary(nil, !remoteIsEnabled()), "peers": func() any { p, self := getPeers(); return map[string]any{"list": p, "self_ips": self} }()})
	})
	mux.HandleFunc("/reconnect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		addOp("您点击了重新连接")
		if snapshotUI().Failed {
			setUIRetry()
		}
		select {
		case retryCh <- struct{}{}:
		default:
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/exit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
		go func() {
			time.Sleep(200 * time.Millisecond)
			closeActiveTsnet()
			if uiLn != nil {
				uiLn.Close()
			}
			cleanupSingleInstance()
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/relaunch-admin", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		cleanupSingleInstance()
		if err := relaunchAsAdmin(); err != nil {
			recreateSingleInstanceLock()
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		closeActiveTsnet()
		writeJSON(w, map[string]any{"ok": true})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			if uiLn != nil {
				uiLn.Close()
			}
			os.Exit(0)
		}()
	})
	mux.HandleFunc("/remote/toggle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		enabled := !remoteIsEnabled()
		cfg := currentConfig()
		cfg.RemoteAssist = &enabled
		if err := saveTailscaleConfigLocal(cfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "保存失败：" + err.Error()})
			return
		}
		setRemoteEnabled(enabled)
		if enabled {
			addOp("您已恢复远程控制")
		} else {
			addOp("您已暂停远程控制")
			cancelDownloadByPause()
			cancelDebianByPause()
		}
		writeJSON(w, map[string]any{"ok": true, "remote_enabled": enabled})
	})
	mux.HandleFunc("/instruct", func(w http.ResponseWriter, r *http.Request) {
		instructMu.Lock()
		defer instructMu.Unlock()
		now := time.Now()
		writeJSON(w, map[string]any{"id": instructID, "title": instructTitle, "body": instructBody, "confirm": instructConfirm, "acked": instructAckedLocked(now), "danger": instructDanger, "expired": instructExpiredLocked(now), "consumed": instructConsumed, "rejected": instructRejected})
	})
	mux.HandleFunc("/instruct/ack", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var ackReq struct {
			ID int `json:"id"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&ackReq)
		title, ok := ackInstruct(ackReq.ID)
		if !ok {
			writeJSON(w, map[string]any{"ok": false, "error": "确认已过期或已使用，请联系客服重新发送"})
			return
		}
		addOp("您已确认：" + title)
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/instruct/reject", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var rejReq struct {
			ID int `json:"id"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&rejReq)
		title, ok := rejectInstruct(rejReq.ID)
		if !ok {
			writeJSON(w, map[string]any{"ok": false, "error": "该弹窗已失效，无法拒绝，请联系客服"})
			return
		}
		addOp("您已拒绝：" + title)
		writeJSON(w, map[string]any{"ok": true, "rejected": true})
	})
	mux.HandleFunc("/activate", func(w http.ResponseWriter, r *http.Request) {
		// 兼容旧激活码表单：转到管理员配置保存逻辑
		if r.Method != http.MethodPost {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if err := saveAdminConfig(r.FormValue("code"), ""); err != "" {
			setUINeedActivation(true, err)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/admin/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, adminStatus())
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			AuthKey    string `json:"auth_key"`
			ControlURL string `json:"control_url"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "参数不正确"})
			return
		}
		needRestart := false
		if errMsg := saveAdminConfig(req.AuthKey, req.ControlURL); errMsg != "" {
			writeJSON(w, map[string]any{"ok": false, "error": errMsg})
			return
		}
		addOp("管理员更新了组网配置")
		resp := map[string]any{"ok": true, "restart_required": needRestart, "admin": adminStatus()}
		if buildAuthKey != "" {
			resp["warning"] = buildInjectedWarning
		}
		writeJSON(w, resp)
	})
	mux.HandleFunc("/admin/remote", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "参数不正确"})
			return
		}
		cfg := currentConfig()
		cfg.RemoteAssist = &req.Enabled
		if err := saveTailscaleConfigLocal(cfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "保存失败：" + err.Error()})
			return
		}
		setRemoteEnabled(req.Enabled)
		if req.Enabled {
			addOp("您已开启客服远程协助")
		} else {
			addOp("您已关闭客服远程协助")
			cancelDownloadByPause()
			cancelDebianByPause()
		}
		writeJSON(w, map[string]any{"ok": true, "remote_enabled": req.Enabled})
	})
	// Port may be taken briefly during UAC relaunch; retry 18080 once before trying fallbacks.
	var ln net.Listener
	var err error
	ports := []string{uiPort, uiPort}
	if uiPort == "18080" {
		ports = append(ports, "18081", "18082", "18083")
	}
	for i, port := range ports {
		ln, err = net.Listen("tcp", "127.0.0.1:"+port)
		if err == nil {
			uiLn = ln
			uiSrv := &http.Server{
				Handler:           uiGuard(mux),
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       60 * time.Second,
				MaxHeaderBytes:    64 << 10,
			}
			go uiSrv.Serve(ln)
			if runtime.GOOS == "windows" {
				openBrowser("http://127.0.0.1:" + port + "/?t=" + uiAuthToken)
			}
			return
		}
		if i == 0 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	log.Printf("ui listen failed: %v", err)
}

func openBrowser(url string) {
	if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		_ = exec.Command("cmd", "/c", "start", "", url).Start()
	}
}

// adminStatus 组网配置状态（不回显机密明文）：configured 按生效
// 机密判断（构建内置也算已配置），effective_source 如实区分来源；
// 内置机密不做打码展示（连首尾片段都不露），保存机密才打码。
func adminStatus() map[string]any {
	cfg := currentConfig()
	source := configSourceOf(buildAuthKey, cfg.AuthKey)
	mask := maskKey(cfg.AuthKey)
	if source == "build" {
		mask = "构建内置机密（不显示）"
	}
	return map[string]any{
		"configured":       source != "none",
		"saved_configured": cfg.AuthKey != "",
		"build_injected":   buildAuthKey != "",
		"effective_source": source,
		"auth_key_mask":    mask,
		"control_url":      cfg.ControlURL,
		"remote_assist":    remoteIsEnabled(),
	}
}

// saveAdminConfig 校验并保存管理员填写的组网机密；等待配置时唤醒
// main 连接。构建内置机密存在时保存仍落盘、但不覆盖内置机密
// （现行行为），调用方须在响应/界面如实提示（buildInjectedWarning）。
func saveAdminConfig(input, control string) string {
	if !validateControlURL(control) {
		return "控制面地址不正确，应为 https:// 开头或留空"
	}
	key, cu := normalizeAuthInput(input, control)
	if key == "" {
		// 只改控制面时保留已保存机密
		if cur := currentConfig(); cur.AuthKey != "" && strings.TrimSpace(input) == "" {
			key, cu = cur.AuthKey, control
		} else {
			return "机密不正确，请粘贴 Tailscale 后台生成的 auth key（tskey-auth- 开头）或 HC2: 授权码（确认整串复制完整、未过期）"
		}
	}
	// HC2 码里带的控制面也要校验，不能只校验手填的那个
	if !validateControlURL(cu) {
		return "控制面地址不正确，应为 https:// 开头或留空"
	}
	cfg := currentConfig()
	keyChanged := cfg.AuthKey != "" && cfg.AuthKey != key
	cfg.AuthKey, cfg.ControlURL = key, cu
	if err := saveTailscaleConfig(cfg); err != nil {
		return "保存失败：" + err.Error()
	}
	if keyChanged {
		atomic.StoreInt32(&wipeTsnetPending, 1)
	}
	snap := snapshotUI()
	if snap.NeedActivation {
		setUINeedActivation(false, "正在连接，请稍候…")
		select {
		case activationCh <- cfg:
		default:
		}
	} else if snap.Failed {
		setUIRetry()
		select {
		case retryCh <- struct{}{}:
		default:
		}
	} else {
		// 已连接时改配置：关闭旧 tsnet，main 循环重读配置自动重连。
		triggerConfigReload()
	}
	return ""
}

// handleHealthz 无机密探活：只回 ok/已入网/尾网 IP，不含令牌，
// 供 firstboot/health-check 脚本裸 curl（uiGuard 对它免 UI 令牌）。
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	snap := snapshotUI()
	ip := ""
	if snap.IPs != "" {
		ip = strings.TrimSpace(strings.Split(snap.IPs, ",")[0])
	}
	writeJSON(w, map[string]any{"ok": true, "connected": snap.Status == "已连接成功！" && ip != "", "tailnet_ip": ip})
}
