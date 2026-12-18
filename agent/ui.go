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
<p><button onclick="navigator.clipboard.writeText(document.getElementById('code').innerText);this.innerText='已复制'">复制配对码</button></p>
<p class="tip">客服检测完成后，会通过弹窗通知你确认安装。安装会清空硬盘，请提前备份重要文件。<br>请保持这个窗口和程序开着，不要关闭。</p>
<button disabled>确认安装（等待客服检测）</button>`, html.EscapeString(uiHostname), html.EscapeString(uiToken))
		}
		fmt.Fprintf(w, `<p class="tip">版本 %s</p>
<div id="mask" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.55);z-index:99">
<div style="background:#fff;max-width:480px;margin:18vh auto;padding:28px;border-radius:16px;text-align:center">
<h2 id="mt"></h2><p id="mb" style="font-size:19px;line-height:1.7;white-space:pre-line"></p>
<button id="mok" style="font-size:19px;padding:14px 44px;border-radius:10px;background:#07c160;color:#fff;border:0;cursor:pointer"></button>
</div></div>
<script>
let shownId=0, wasActivation=%v;
async function poll(){
 try{
  const s=await (await fetch('/uistatus')).json();
  document.getElementById('status').innerText=s.status;
  if(wasActivation && !s.need_activation){ location.reload(); return; }
  const d=await (await fetch('/instruct')).json();
  if(d.id>shownId && !d.acked){
    shownId=d.id;
    document.getElementById('mt').innerText=d.title;
    document.getElementById('mb').innerText=d.body;
    document.getElementById('mok').innerText=d.confirm;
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
		writeJSON(w, map[string]any{"status": uiStatus, "need_activation": uiNeedActivation, "hostname": uiHostname})
	})
	mux.HandleFunc("/instruct", func(w http.ResponseWriter, r *http.Request) {
		instructMu.Lock()
		defer instructMu.Unlock()
		writeJSON(w, map[string]any{"id": instructID, "title": instructTitle, "body": instructBody, "confirm": instructConfirm, "acked": instructAcked})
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
		if code == "" {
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
