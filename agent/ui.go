package main

import (
	"fmt"
	"html"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
)

var uiStatus = "正在连接，请稍候…"
var uiHostname, uiToken, uiIPs string
var uiNeedActivation bool
var activationCh = make(chan string, 1)

func startUI() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		refresh := ""
		if !uiNeedActivation {
			refresh = `<meta http-equiv="refresh" content="5">`
		}
		fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>家庭 NAS 安装助手</title>%s
<style>body{font-family:sans-serif;max-width:560px;margin:60px auto;padding:0 20px;text-align:center;color:#222}
.code{font-size:24px;font-weight:bold;background:#f0f0f0;padding:16px;border-radius:12px;word-break:break-all}
button{font-size:18px;padding:12px 32px;border-radius:10px;cursor:pointer}
textarea{width:100%%;height:110px;font-size:15px;padding:10px;border-radius:10px;box-sizing:border-box}
.tip{color:#666;font-size:14px;line-height:1.6}</style></head><body>
<h1>家庭 NAS 安装助手</h1><p>%s</p>`, refresh, html.EscapeString(uiStatus))
		if uiNeedActivation {
			fmt.Fprint(w, `<p>把客服给你的激活码粘贴到下面，然后点连接：</p>
<form method="post" action="/activate"><textarea name="code" placeholder="HC2:..."></textarea>
<p><button type="submit">连接</button></p></form>
<p class="tip">激活码只能用一次。连接成功后页面会显示配对码，把配对码发给客服即可，全程不用敲命令。</p>`)
		} else if uiToken != "" {
			fmt.Fprintf(w, `<p>把下面的配对码发给客服：</p><div class="code" id="code">%s<br>%s</div>
<p><button onclick="navigator.clipboard.writeText(document.getElementById('code').innerText);this.innerText='已复制'">复制配对码</button></p>
<p class="tip">客服检测完成后，会通知你确认安装。安装会清空硬盘，请提前备份重要文件。<br>请保持这个窗口和程序开着，不要关闭。</p>
<button disabled>确认安装（等待客服检测）</button>`, html.EscapeString(uiHostname), html.EscapeString(uiToken))
		}
		fmt.Fprintf(w, `<p class="tip">版本 %s</p></body></html>`, version)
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
	go http.ListenAndServe("127.0.0.1:18080", mux)
	if runtime.GOOS == "windows" {
		exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:18080").Start()
	}
}
