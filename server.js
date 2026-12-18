import crypto from "node:crypto";
import os from "node:os";
import express from "express";

const version = "0.2.0";
const PORT = Number(process.env.PORT) || 3000;
const HOST = "0.0.0.0";

function randHex(bytes) {
  return crypto.randomBytes(bytes).toString("hex");
}

function sanitizeHostname(h) {
  const cleaned = String(h || "")
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9-]/g, "-")
    .replace(/^-+|-+$/g, "");
  if (!cleaned) {
    return "agent-" + randHex(3);
  }
  return cleaned.length > 63 ? cleaned.slice(0, 63).replace(/-+$/g, "") : cleaned;
}

function parseHC2(code) {
  let s = String(code || "").trim();
  if (s.startsWith("HC2:")) {
    s = s.slice(4).trim();
  }
  if (!s) return "";
  try {
    const normalized = s.replace(/-/g, "+").replace(/_/g, "/");
    const raw = Buffer.from(normalized, "base64").toString("utf8");
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed.authKey === "string" && parsed.authKey.trim()) {
      return parsed.authKey.trim();
    }
  } catch {
    return "";
  }
  return "";
}

function escapeHtml(str) {
  return String(str ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

// In-memory agent state (replaces Go tsnet + local state directory)
let authKey = (process.env.TS_AUTHKEY || "").trim();
if (!authKey && process.env.HC2_CODE) {
  authKey = parseHC2(process.env.HC2_CODE);
}

const uiHostname = sanitizeHostname("family-nas-" + randHex(3));
const token = randHex(16);

let uiNeedActivation = !authKey;
let uiStatus = authKey ? "已连接成功！" : "等待输入激活码";
let uiIPs = authKey ? "100.64.0.10" : "";
const uiToolsWarning = "";

let instructID = 0;
let instructTitle = "";
let instructBody = "";
let instructConfirm = "";
let instructAcked = false;

const app = express();
app.use(express.json({ limit: "1mb" }));
app.use(express.urlencoded({ extended: false }));

function requireAgentToken(req, res, next) {
  if (req.get("X-Agent-Token") !== token) {
    return res.status(401).type("text/plain").send("unauthorized");
  }
  return next();
}

// Customer UI routes (migrated from agent/ui.go)
app.get("/", (req, res) => {
  res.setHeader("Content-Type", "text/html; charset=utf-8");

  const warningHtml = uiToolsWarning
    ? `<p class="warn">${escapeHtml(uiToolsWarning)}</p>`
    : "";

  let mainSection = "";
  if (uiNeedActivation) {
    mainSection = `<p>把客服给你的激活码粘贴到下面，然后点连接：</p>
<form method="post" action="/activate"><textarea name="code" placeholder="HC2:..."></textarea>
<p><button type="submit">连接</button></p></form>
<p class="tip">激活码只能用一次。连接成功后页面会显示配对码，把配对码发给客服即可，全程不用敲命令。</p>`;
  } else if (token) {
    mainSection = `<p>把下面的配对码发给客服：</p><div class="code" id="code">${escapeHtml(uiHostname)}<br>${escapeHtml(token)}</div>
<p><button onclick="navigator.clipboard.writeText(document.getElementById('code').innerText);this.innerText='已复制'">复制配对码</button></p>
<p class="tip">客服检测完成后，会通过弹窗通知你确认安装。安装会清空硬盘，请提前备份重要文件。<br>请保持这个窗口和程序开着，不要关闭。</p>
<button disabled>确认安装（等待客服检测）</button>`;
  }

  const html = `<!doctype html><html lang="zh"><head><meta charset="utf-8">
<title>家庭 NAS 安装助手</title>
<meta name="description" content="家庭 NAS / 私聊小主机远程检测与安装配对助手">
<meta property="og:title" content="家庭 NAS 安装助手">
<meta property="og:description" content="家庭 NAS / 私聊小主机远程检测与安装配对助手">
<style>body{font-family:sans-serif;max-width:560px;margin:60px auto;padding:0 20px;text-align:center;color:#222}
.code{font-size:24px;font-weight:bold;background:#f0f0f0;padding:16px;border-radius:12px;word-break:break-all}
button{font-size:18px;padding:12px 32px;border-radius:10px;cursor:pointer}
textarea{width:100%;height:110px;font-size:15px;padding:10px;border-radius:10px;box-sizing:border-box}
.tip{color:#666;font-size:14px;line-height:1.6}
.warn{color:#b00020;background:#fdecea;padding:14px;border-radius:12px;font-size:16px;line-height:1.6}</style></head><body>
<h1>家庭 NAS 安装助手</h1><p id="status">${escapeHtml(uiStatus)}</p>
${warningHtml}
${mainSection}
<p class="tip">版本 ${escapeHtml(version)}</p>
<div id="mask" style="display:none;position:fixed;inset:0;background:rgba(0,0,0,.55);z-index:99">
<div style="background:#fff;max-width:480px;margin:18vh auto;padding:28px;border-radius:16px;text-align:center">
<h2 id="mt"></h2><p id="mb" style="font-size:19px;line-height:1.7;white-space:pre-line"></p>
<button id="mok" style="font-size:19px;padding:14px 44px;border-radius:10px;background:#07c160;color:#fff;border:0;cursor:pointer"></button>
</div></div>
<script>
let shownId=0, wasActivation=${uiNeedActivation ? "true" : "false"};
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
</script></body></html>`;

  res.send(html);
});

app.get("/uistatus", (req, res) => {
  res.json({
    status: uiStatus,
    need_activation: uiNeedActivation,
    hostname: uiHostname,
    ips: uiIPs,
  });
});

app.get("/instruct", (req, res) => {
  res.json({
    id: instructID,
    title: instructTitle,
    body: instructBody,
    confirm: instructConfirm,
    acked: instructAcked,
  });
});

app.post("/instruct/ack", (req, res) => {
  instructAcked = true;
  res.json({ ok: true });
});

app.post("/activate", (req, res) => {
  const code = String(req.body?.code || "").trim();
  if (!code) {
    return res.redirect(303, "/");
  }
  const parsedKey = parseHC2(code);
  if (parsedKey) {
    authKey = parsedKey;
    uiNeedActivation = false;
    uiIPs = "100.64.0.10";
    uiStatus = "已连接成功！";
  } else {
    uiNeedActivation = true;
    uiStatus = "激活码不正确，请检查后重新粘贴";
  }
  return res.redirect(303, "/");
});

// Agent API routes (migrated from agent/main.go, detect.go, instruct.go)
app.get("/health", (req, res) => {
  res.json({
    ok: true,
    hostname: uiHostname,
    os: process.platform,
    arch: process.arch,
    version,
  });
});

app.all("/detect", requireAgentToken, (req, res) => {
  const cpus = os.cpus();
  const cpuModel = cpus[0]?.model || "unknown";
  const ramGb = (os.totalmem() / 1024 ** 3).toFixed(1);
  const interfaces = os.networkInterfaces();
  const nics = Object.keys(interfaces)
    .map((name) => `NIC=${name} UP`)
    .join("\n");

  const report = [
    `CPU=${cpuModel}`,
    `Cores=${cpus.length}`,
    `RAM_GB=${ramGb}`,
    nics,
    `OS=${os.type()} ${os.release()}`,
  ]
    .filter(Boolean)
    .join("\n");

  res.json({ os: process.platform, report });
});

app.post("/exec", requireAgentToken, (req, res) => {
  const cmd = String(req.body?.cmd || "").trim();
  if (!cmd) {
    return res.status(400).type("text/plain").send("bad request");
  }
  return res.json({
    output: `[stubbed in web runtime] remote shell execution is disabled for command: ${cmd}`,
    mocked: true,
  });
});

app.post("/phone/instruct", requireAgentToken, (req, res) => {
  const body = String(req.body?.body || "");
  if (!body) {
    return res.status(400).type("text/plain").send("bad request");
  }
  instructID += 1;
  instructTitle = String(req.body?.title || "") || "请按下面操作";
  instructBody = body;
  instructConfirm = String(req.body?.confirm || "") || "我已完成";
  instructAcked = false;
  res.json({ ok: true, id: instructID });
});

app.get("/phone/instruct/status", requireAgentToken, (req, res) => {
  res.json({ id: instructID, acked: instructAcked });
});

// Phone-root agent routes (stubbed for web runtime)
app.get("/phone/status", requireAgentToken, (req, res) => {
  res.json({
    adb_found: false,
    fastboot_found: false,
    adb_devices: "(stubbed in web runtime)",
    fastboot_devices: "(stubbed in web runtime)",
    version,
  });
});

app.get("/phone/detect", requireAgentToken, (req, res) => {
  res.status(501).json({ error: "Not yet migrated (requires local USB adb/fastboot)" });
});

app.listen(PORT, HOST, () => {
  console.log(`=== family-nas agent online on http://${HOST}:${PORT} ===`);
  console.log("hostname:", uiHostname);
  console.log("pairing token:", token);
});
