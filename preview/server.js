'use strict';

const fs = require('fs');
const http = require('http');
const path = require('path');

const ROOT = path.resolve(__dirname, '..');
const PORT = Number(process.env.PORT) || 3000;

const DOCS = [
  { key: 'suggestions', title: 'SUGGESTIONS.txt（给 Muse 回复）', rel: 'SUGGESTIONS.txt' },
  { key: 'muse', title: 'MUSE_REVIEW.txt（Muse 建议）', rel: 'MUSE_REVIEW.txt' },
  { key: 'debian', title: 'Debian 刷机设计文档', rel: 'docs/DEBIAN_INSTALL_DESIGN.md' },
  { key: 'plan', title: 'PLAN.md（完善清单）', rel: 'PLAN.md' },
  { key: 'req', title: 'REQUIREMENTS.txt（项目约定）', rel: 'REQUIREMENTS.txt' },
  { key: 'readme', title: 'README.md', rel: 'README.md' },
];

function escapeHtml(s) {
  return String(s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function listFiles(relDir) {
  const full = path.join(ROOT, relDir);
  try {
    return fs.readdirSync(full).sort();
  } catch {
    return [];
  }
}

function readDoc(rel) {
  try {
    return fs.readFileSync(path.join(ROOT, rel), 'utf8');
  } catch {
    return '（文件不存在或无法读取）';
  }
}

function renderPage(activeKey) {
  const doc = DOCS.find((d) => d.key === activeKey) || DOCS[0];
  const content = readDoc(doc.rel);
  const nasFiles = listFiles('agent');
  const phoneFiles = listFiles('phone-root/agent');
  const deployFiles = listFiles('deploy');

  const navLinks = DOCS.map((d) => {
    const cls = d.key === doc.key ? 'tab active' : 'tab';
    return `<a class="${cls}" href="/?doc=${encodeURIComponent(d.key)}">${escapeHtml(d.title)}</a>`;
  }).join('');

  return `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>家庭 NAS &amp; phone-root 项目预览</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; margin: 0; background: #f6f7f9; color: #1f2328; }
    .wrap { max-width: 980px; margin: 24px auto; padding: 0 16px; }
    .notice { background: #fff8e1; border: 1px solid #f0d58c; border-radius: 10px; padding: 14px 16px; margin-bottom: 18px; line-height: 1.6; font-size: 14px; }
    .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 12px; margin-bottom: 18px; }
    .card { background: #fff; border: 1px solid #e5e7eb; border-radius: 10px; padding: 14px 16px; }
    .card h2 { margin: 0 0 8px; font-size: 15px; }
    .files { margin: 0; padding-left: 18px; font-family: ui-monospace, monospace; font-size: 13px; color: #374151; line-height: 1.6; }
    .tabs { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 12px; }
    .tab { text-decoration: none; color: #374151; background: #fff; border: 1px solid #d1d5db; padding: 7px 12px; border-radius: 8px; font-size: 13px; }
    .tab.active { background: #111827; color: #fff; border-color: #111827; }
    pre { background: #fff; border: 1px solid #e5e7eb; border-radius: 10px; padding: 16px; overflow: auto; font-size: 13px; line-height: 1.6; white-space: pre-wrap; word-break: break-word; }
  </style>
</head>
<body>
  <div class="wrap">
    <h1>家庭 NAS / 私聊小主机 &amp; phone-root</h1>
    <div class="notice">
      本预览页仅用于满足开发服务器端口 3000 展示项目文档与目录结构；实际交付产物是 <code>agent/</code> 与 <code>phone-root/agent/</code> 两个独立 Go + tsnet 可执行程序，通过 GitHub Actions 工作流构建，不在此预览容器中运行 Tailscale 组网。
    </div>
    <div class="grid">
      <div class="card">
        <h2>agent/（family-nas-agent.exe）</h2>
        <ul class="files">${nasFiles.map((f) => `<li>${escapeHtml(f)}</li>`).join('')}</ul>
      </div>
      <div class="card">
        <h2>phone-root/agent/（phone-root-agent.exe）</h2>
        <ul class="files">${phoneFiles.map((f) => `<li>${escapeHtml(f)}</li>`).join('')}</ul>
      </div>
      <div class="card">
        <h2>deploy/（部署清单）</h2>
        <ul class="files">${deployFiles.map((f) => `<li>${escapeHtml(f)}</li>`).join('')}</ul>
      </div>
    </div>
    <div class="tabs">${navLinks}</div>
    <pre>${escapeHtml(content)}</pre>
  </div>
</body>
</html>`;
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url || '/', `http://${req.headers.host || 'localhost'}`);
  if (url.pathname === '/health') {
    res.writeHead(200, { 'Content-Type': 'application/json; charset=utf-8' });
    res.end(JSON.stringify({ ok: true }));
    return;
  }
  const activeKey = url.searchParams.get('doc') || 'suggestions';
  res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
  res.end(renderPage(activeKey));
});

server.listen(PORT, '0.0.0.0', () => {
  console.log(`Preview server listening on http://0.0.0.0:${PORT}`);
});

function shutdown() {
  server.close(() => process.exit(0));
  setTimeout(() => process.exit(0), 1000).unref();
}

process.on('SIGTERM', shutdown);
process.on('SIGINT', shutdown);
