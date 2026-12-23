package main

import (
	"context"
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
var activationCh = make(chan string, 1)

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
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command",
		"([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)")
	capw := &cappedWriter{limit: 4096}
	cmd.Stdout = capw
	err := runCmdTree(ctx, cmd)
	out, _ := capw.bytes()
	if err == nil && strings.TrimSpace(string(out)) == "False" {
		uiMu.Lock()
		uiAdminWarning = "当前不是管理员权限，硬件检测可能不准确、后续安装也需要管理员权限。请关闭程序，右键本程序 → 以管理员身份运行。"
		uiMu.Unlock()
	}
}

var uiLn net.Listener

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
		if port != "" && port != "18080" && port != "18081" && port != "18082" && port != "18083" {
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
	// 随机源失败必须 fail closed（randHex 内部 Fatal），
	// 绝不能让 uiAuthToken 为空导致 uiGuard 跳过鉴权。
	uiAuthToken = randHex(16)
	if stateDir != "" {
		_ = os.MkdirAll(stateDir, 0o700)
		if err := writeFileAtomic(filepath.Join(stateDir, "ui-token"), []byte(uiAuthToken), 0o600); err != nil {
			log.Printf("write ui-token failed (existing-instance UI open may fail): %v", err)
		}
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
	initUIAuth(remoteStateDir)
	checkAdminWarning() // 同步执行，首屏即显示管理员警告
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		snap := snapshotUI()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>手机 Root 助手</title>
<style>body{font-family:sans-serif;max-width:560px;margin:60px auto;padding:0 20px;text-align:center;color:#222}
.code{font-size:24px;font-weight:bold;background:#f0f0f0;padding:16px;border-radius:12px;word-break:break-all}
button{font-size:18px;padding:12px 32px;border-radius:10px;cursor:pointer}
textarea{width:100%%;height:110px;font-size:15px;padding:10px;border-radius:10px;box-sizing:border-box}
.tip{color:#666;font-size:14px;line-height:1.6}
.warn{color:#b00020;background:#fdecea;padding:14px;border-radius:12px;font-size:16px;line-height:1.6}
.badge{font-size:22px;font-weight:bold;padding:12px 16px;border-radius:12px;margin:14px 0;background:#f5f5f5;color:#555}</style></head><body>
<h1>手机 Root 助手</h1><p class="warn">真刷未开放：当前只做检测和 dry-run 计划，不执行刷机。客服弹窗确认也只是计划确认，不会刷入。</p><div id="connState" class="badge">未连接</div><p id="status">%s</p>`, html.EscapeString(snap.Status))
		if snap.ToolsWarning != "" {
			fmt.Fprintf(w, `<p class="warn">%s</p>`, html.EscapeString(snap.ToolsWarning))
		}
		fmt.Fprintf(w, `<div class="warn" id="adminWarn" style="display:%s"><span id="adminWarnText">%s</span><p style="margin:10px 0 0"><button onclick="relaunchAdmin(this)" style="background:#b00020;color:#fff;border:0;font-size:16px;padding:10px 22px">一键以管理员身份重启</button></p></div>`,
			map[bool]string{true: "block", false: "none"}[snap.AdminWarning != ""], html.EscapeString(snap.AdminWarning))
		if snap.NeedActivation {
			fmt.Fprint(w, `<p>把你的 Tailscale 机密（tskey-auth-...）或客服激活码粘贴到下面，然后点连接：</p>
<form method="post" action="/activate"><textarea name="code" placeholder="tskey-auth-... 或 HC2:..."></textarea>
<p><button type="submit">连接</button></p></form>
<p class="tip">连接成功后页面会显示配对码，把配对码发给客服即可，全程不用敲命令。</p>`)
		} else if snap.Token != "" {
			fmt.Fprintf(w, `<p>把下面的配对码发给客服：</p><div class="code" id="code">%s<br>%s</div>
<p><button onclick="copyCode(this)">复制配对码</button></p>
<p class="tip">请把手机用数据线连上这台电脑，并打开 USB 调试。刷机前请备份手机数据。<br>请保持这个窗口和程序开着，不要关闭。</p>
<p class="tip" id="flow">流程：正在连接客服…</p>`, html.EscapeString(snap.Hostname), html.EscapeString(snap.Token))
		}
		fmt.Fprint(w, `<hr style="margin:28px 0;border:0;border-top:1px solid #ddd">
<p><button id="remoteBtn" onclick="toggleRemote()">暂停远程控制</button></p>
<p id="remoteErr" class="tip" style="color:#b00020;display:none"></p>
<p><button id="reconnectBtn" onclick="reconnect()" style="display:none;background:#07c160;color:#fff;border:0">重新连接</button>
<button id="exitBtn" onclick="exitProgram()">退出程序</button></p>
<p class="tip">暂停后客服无法远程操作这台电脑，恢复后才能继续。</p>
<p id="phoneHint" style="font-size:17px;font-weight:bold"></p>
<p id="flashStage" style="font-size:15px;font-weight:bold;color:#137333"></p>
<p class="tip" id="download"></p>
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
 if(rb){ rb.innerText=enabled?'暂停远程控制':'恢复远程控制'; rb.style.background=enabled?'':'#b00020'; rb.style.color=enabled?'':'#fff'; }
}
async function toggleRemote(){
 const rb=document.getElementById('remoteBtn');
 const re=document.getElementById('remoteErr');
 if(rb) rb.disabled=true;
 try{
  const s=await (await fetch('/remote/toggle',{method:'POST'})).json();
  if(!s.ok){
   if(re){ re.innerText=s.error||'切换失败，请重试'; re.style.display='block'; }
   return;
  }
  if(re){ re.innerText=''; re.style.display='none'; }
  applyRemote(s.remote_enabled);
 }catch(e){
  if(re){ re.innerText='请求失败，请重试'; re.style.display='block'; }
 }finally{
  if(rb) rb.disabled=false;
 }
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
  const ph=document.getElementById('phoneHint');
  if(ph && s.phone_hint) ph.innerText=s.phone_hint;
  const fs=document.getElementById('flashStage');
  if(fs && s.flash_stage){
    const st=s.flash_stage;
    const statusMap={idle:'待开始',running:'进行中',done:'已完成',blocked:'需处理',error:'异常'};
    fs.innerText='刷机进度：第 '+st.step_num+'/'+st.total_steps+' 步 · '+st.label+'（'+(statusMap[st.status]||st.status)+'）'+(st.detail?' — '+st.detail:'');
    fs.style.color=(st.status==='blocked'||st.status==='error')?'#b00020':(st.status==='done'?'#137333':'#0b57d0');
  }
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
	mux.HandleFunc("/uistatus", func(w http.ResponseWriter, r *http.Request) {
		snap := snapshotUI()
		writeJSON(w, map[string]any{"status": snap.Status, "need_activation": snap.NeedActivation, "hostname": snap.Hostname, "token": snap.Token, "remote_enabled": remoteIsEnabled(), "remote_busy": isRemoteBusy(), "ops": recentOps(), "failed": snap.Failed, "admin_warning": snap.AdminWarning, "download": downloadStatus(), "version": displayVersion(), "phone_hint": phoneHint(), "flash_stage": getFlashStage()})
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
			killAllProcTrees()
			cancelDownloadByPause()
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
		// 先释放真锁再提权启动新进程，否则新进程拿不到锁会误判双开退出。
		cleanupSingleInstance()
		if err := relaunchAsAdmin(); err != nil {
			if !reacquireSingleInstanceLock() {
				// 锁已被其他实例接管，本进程必须退出避免双开。
				writeJSON(w, map[string]any{"ok": false, "error": "another instance took over, this process will exit"})
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				go func() {
					time.Sleep(150 * time.Millisecond)
					os.Exit(0)
				}()
				return
			}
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
		enabled, err := toggleRemoteChecked()
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "保存失败：" + err.Error()})
			return
		}
		if enabled {
			addOp("您已恢复远程控制")
		} else {
			addOp("您已暂停远程控制")
		}
		writeJSON(w, map[string]any{"ok": true, "remote_enabled": enabled})
	})
	mux.HandleFunc("/instruct", func(w http.ResponseWriter, r *http.Request) {
		instructMu.Lock()
		defer instructMu.Unlock()
		now := time.Now()
		writeJSON(w, map[string]any{"id": instructID, "title": instructTitle, "body": instructBody, "confirm": instructConfirm, "acked": instructAckedLocked(now), "danger": instructDanger, "expired": instructExpiredLocked(now), "consumed": instructConsumed, "rejected": instructRejectedLocked()})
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
		// 已拒绝的弹窗不能再确认：此处先拦截并返回明确的 rejected 提示
		// （phone.go 的 ackInstruct 内部也会校验 instructRejectedLocked 作为兜底）。
		if instructIsRejected(ackReq.ID) {
			writeJSON(w, map[string]any{"ok": false, "error": "您已拒绝该操作，如需继续请联系客服重新发送确认弹窗", "rejected": true})
			return
		}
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
		if r.Method != http.MethodPost {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if !snapshotUI().NeedActivation {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		code := strings.TrimSpace(r.FormValue("code"))
		if k, _ := parseAuthInputFull(code); k == "" {
			setUINeedActivation(true, "机密或激活码不正确，请检查后重新粘贴")
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		setUINeedActivation(false, "正在连接，请稍候…")
		select {
		case activationCh <- code:
		default:
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	// Port may be taken briefly during UAC relaunch; retry 18080 once before trying fallbacks.
	var ln net.Listener
	var err error
	ports := []string{"18080", "18080", "18081", "18082", "18083"}
	for i, port := range ports {
		ln, err = net.Listen("tcp", "127.0.0.1:"+port)
		if err == nil {
			uiLn = ln
			go (&http.Server{Handler: uiGuard(mux), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}).Serve(ln)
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
