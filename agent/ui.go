package main

import (
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
)

var uiStatus = "正在连接，请稍候…"
var uiHostname, uiToken, uiIPs string
var uiNeedActivation bool
var uiToolsWarning string
var activationCh = make(chan string, 1)

func startUI() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>家庭 NAS 安装助手</title>
<style>body{font-family:sans-serif;max-width:560px;margin:60px auto;padding:0 20px;text-align:center;color:#222}
.code{font-size:24px;font-weight:bold;background:#f0f0f0;padding:16px;border-radius:12px;word-break:break-all}
button{font-size:18px;padding:12px 32px;border-radius:10px;cursor:pointer}
textarea{width:100%%;height:110px;font-size:15px;padding:10px;border-radius:10px;box-sizing:border-box}
.tip{color:#666;font-size:14px;line-height:1.6}
.warn{color:#b00020;background:#fdecea;padding:14px;border-radius:12px;font-size:16px;line-height:1.6}</style></head><body>
<h1>家庭 NAS 安装助手</h1><p id="status">%s</p>`, html.EscapeString(uiStatus))
		if uiToolsWarning != "" {
			fmt.Fprintf(w, `<p class="warn">%s</p>`, html.EscapeString(uiToolsWarning))
		}
		if uiNeedActivation {
			fmt.Fprint(w, `<p>把客服给你的激活码粘贴到下面，然后点连接：</p>
<form method="post" action="/activate"><textarea name="code" placeholder="HC2:..."></textarea>
<p><button type="submit">连接</button></p></form>
<p class="tip">激活码只能用一次。连接成功后页面会显示配对码，把配对码发给客服即可，全程不用敲命令。</p>`)
		} else if uiToken != "" {
			fmt.Fprintf(w, `<p>把下面的配对码发给客服：</p><div class="code" id="code">%s<br>%s</div>
<p><button onclick="copyCode(this)">复制配对码</button></p>
<p class="tip">客服检测完成后，会通过弹窗通知你确认安装。安装会清空硬盘，请提前备份重要文件。<br>请保持这个窗口和程序开着，不要关闭。</p>
<button disabled>确认安装（等待客服检测）</button>`, html.EscapeString(uiHostname), html.EscapeString(uiToken))
		}
		fmt.Fprint(w, `<hr style="margin:28px 0;border:0;border-top:1px solid #ddd">
<p><button id="remoteBtn" onclick="toggleRemote()">暂停远程控制</button></p>
<p class="tip">暂停后客服无法远程操作这台电脑，恢复后才能继续。</p>
<div style="text-align:left"><p style="font-weight:bold">最近操作记录</p><ul id="ops" style="color:#555;font-size:14px;line-height:1.7;padding-left:20px"></ul></div>`)
		fmt.Fprintf(w, `<p class="tip">版本 %s</p>
<div id="mask" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.55);z-index:99">
<div id="mbox" style="background:#fff;max-width:480px;margin:18vh auto;padding:28px;border-radius:16px;text-align:center">
<h2 id="mt"></h2><p id="mb" style="font-size:19px;line-height:1.7;white-space:pre-line"></p>
<button id="mok" style="font-size:19px;padding:14px 44px;border-radius:10px;background:#07c160;color:#fff;border:0;cursor:pointer"></button>
</div></div>
<script>
let shownId=0, wasActivation=%v;
async function copyCode(btn){
 const text=document.getElementById('code').innerText;
 try{ await navigator.clipboard.writeText(text); btn.innerText='已复制'; return; }catch(e){}
 const ta=document.createElement('textarea'); ta.value=text; ta.style.position='fixed'; ta.style.opacity='0';
 document.body.appendChild(ta); ta.select();
 let ok=false; try{ ok=document.execCommand('copy'); }catch(e){}
 document.body.removeChild(ta);
 btn.innerText=ok?'已复制':'复制失败，请长按选中配对码手动复制';
}
async function toggleRemote(){
 try{ await fetch('/remote/toggle',{method:'POST'}); }catch(e){}
}
async function poll(){
 try{
  const s=await (await fetch('/uistatus')).json();
  document.getElementById('status').innerText=s.status;
  const rb=document.getElementById('remoteBtn');
  if(rb){ rb.innerText=s.remote_enabled?'暂停远程控制':'恢复远程控制'; rb.style.background=s.remote_enabled?'':'#b00020'; rb.style.color=s.remote_enabled?'':'#fff'; }
  const ul=document.getElementById('ops');
  if(ul && s.ops){ ul.innerHTML=''; s.ops.forEach(function(o){ const li=document.createElement('li'); li.innerText=o; ul.appendChild(li); }); }
  if(wasActivation && !s.need_activation){ location.reload(); return; }
  const d=await (await fetch('/instruct')).json();
  if(d.id>shownId && !d.acked){
    shownId=d.id;
    document.getElementById('mt').innerText=d.title;
    document.getElementById('mb').innerText=d.body;
    document.getElementById('mok').innerText=d.confirm;
    const box=document.getElementById('mbox'), ok=document.getElementById('mok'), mt=document.getElementById('mt');
    if(d.danger){
      box.style.border='5px solid #b00020'; mt.style.color='#b00020';
      mt.innerText='【重要】'+d.title; ok.style.background='#b00020';
    }else{
      box.style.border=''; mt.style.color=''; ok.style.background='#07c160';
    }
    document.getElementById('mask').style.display='block';
  }
 }catch(e){}
 setTimeout(poll,2000);
}
document.getElementById('mok').onclick=async()=>{
 await fetch('/instruct/ack',{method:'POST'});
 document.getElementById('mask').style.display='none';
};
poll();
</script></body></html>`, version, uiNeedActivation)
	})
	mux.HandleFunc("/uistatus", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"status": uiStatus, "need_activation": uiNeedActivation, "hostname": uiHostname, "remote_enabled": remoteIsEnabled(), "ops": recentOps()})
	})
	mux.HandleFunc("/remote/toggle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		enabled := toggleRemote()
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
		writeJSON(w, map[string]any{"id": instructID, "title": instructTitle, "body": instructBody, "confirm": instructConfirm, "acked": instructAcked, "danger": instructDanger})
	})
	mux.HandleFunc("/instruct/ack", func(w http.ResponseWriter, r *http.Request) {
		instructMu.Lock()
		instructAcked = true
		instructMu.Unlock()
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/activate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		code := strings.TrimSpace(r.FormValue("code"))
		if code == "" || parseHC2(code) == "" {
			uiNeedActivation = true
			uiStatus = "激活码不正确，请检查后重新粘贴"
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		uiNeedActivation = false
		uiStatus = "正在连接，请稍候…"
		select {
		case activationCh <- code:
		default:
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	// Port may be taken by a previous instance; try a few.
	var ln net.Listener
	var err error
	for _, port := range []string{"18080", "18081", "18082", "18083"} {
		ln, err = net.Listen("tcp", "127.0.0.1:"+port)
		if err == nil {
			go http.Serve(ln, mux)
			if runtime.GOOS == "windows" {
				exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:"+port).Start()
			}
			return
		}
	}
	log.Printf("ui listen failed: %v", err)
}
