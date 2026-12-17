package main

import (
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
)

var uiStatus = "正在连接，请稍候…"
var uiHostname, uiToken, uiIPs string

func startUI() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>家庭 NAS 安装助手</title>
<meta http-equiv="refresh" content="5">
<style>body{font-family:sans-serif;max-width:560px;margin:60px auto;padding:0 20px;text-align:center}
.code{font-size:28px;font-weight:bold;background:#f0f0f0;padding:16px;border-radius:12px;word-break:break-all}
button{font-size:18px;padding:12px 32px;border-radius:10px}</style></head><body>
<h1>家庭 NAS 安装助手</h1><p>%s</p>`, uiStatus)
		if uiToken != "" {
			fmt.Fprintf(w, `<p>把下面的配对码发给客服：</p><div class="code">%s<br>%s</div>
<p>客服检测完成后，会通知你确认安装。安装会清空硬盘，请提前备份重要文件。</p>
<button disabled>确认安装（等待客服检测）</button>`, uiHostname, uiToken)
		}
		fmt.Fprint(w, `</body></html>`)
	})
	go http.ListenAndServe("127.0.0.1:18080", mux)
	if runtime.GOOS == "windows" {
		exec.Command("rundll32", "url.dll,FileProtocolHandler", "http://127.0.0.1:18080").Start()
	}
}
