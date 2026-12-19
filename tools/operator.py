#!/usr/bin/env python3
"""客服备用操作工具：不依赖 Muse，任何人/任何能跑终端的 AI 都能用。

前提（缺一不可）：
1. 操作者设备在客服组网内且被 ACL 放行（管理员/operator）；客户 exe 构建注入机密自动入网，客户无需任何组网操作。只聊天、没有终端的 AI 用不了。
2. 拿到客户 exe 界面显示的配对令牌（pairing token）和组网地址（100.x 或主机名）。

用法示例（Windows / macOS / Linux，Python 3，无第三方依赖）：
  python operator.py --host 100.x.x.x --token 配对令牌 health
  python operator.py --host 100.x.x.x --token 配对令牌 detect
  python operator.py --host 100.x.x.x --token 配对令牌 debian-check
  python operator.py --host 100.x.x.x --token 配对令牌 exec "whoami"
  python operator.py --host 100.x.x.x --token 配对令牌 popup "标题" "请插上网线"
  python operator.py --host 100.x.x.x --token 配对令牌 popup-status
  # 手机刷 root exe（同一套令牌鉴权，端口同为 8765）：
  python operator.py --host 100.x.x.x --token 配对令牌 phone-status
  python operator.py --host 100.x.x.x --token 配对令牌 phone-detect

令牌也可放环境变量 AGENT_TOKEN，避免出现在命令历史里：
  AGENT_TOKEN=xxxx python operator.py --host 100.x.x.x detect

危险操作（Debian 安装）不在本工具里一键完成：必须先按手册走
debian-check -> dry_run -> 客户 danger 弹窗确认 -> 正式安装，
且当前版本引导写入未实现，只到 staged，不能当已刷完。
"""
import argparse
import json
import os
import sys
import urllib.error
import urllib.request


def call(host, token, method, path, payload=None, timeout=120):
    url = f"http://{host}:8765{path}"
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("X-Agent-Token", token)
    if data:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            body = resp.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        body = e.read().decode("utf-8", "replace")
        print(f"HTTP {e.code}: {body}", file=sys.stderr)
        if e.code == 401:
            print("令牌不对：核对客户界面上的配对令牌，别带空格。", file=sys.stderr)
        sys.exit(1)
    except OSError as e:
        print(f"连不上 {url}：{e}", file=sys.stderr)
        print("先查：Tailscale 是否已连上客户组网、客户 exe 是否还开着、"
              "地址是不是组网的 100.x 地址、客户有没有暂停远程控制。",
              file=sys.stderr)
        sys.exit(1)
    try:
        print(json.dumps(json.loads(body), ensure_ascii=False, indent=2))
    except json.JSONDecodeError:
        print(body)


def main():
    p = argparse.ArgumentParser(description="family-nas / phone-root 客服备用操作工具")
    p.add_argument("--host", required=True, help="客户组网地址，如 100.x.x.x 或主机名")
    p.add_argument("--token", default=os.environ.get("AGENT_TOKEN", ""),
                   help="配对令牌（或环境变量 AGENT_TOKEN）")
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("health", help="探活")
    sub.add_parser("detect", help="NAS exe：检测硬件")
    sub.add_parser("debian-check", help="NAS exe：Debian 安装前置检查（只读）")
    sub.add_parser("debian-status", help="NAS exe：Debian 安装状态")
    sub.add_parser("phone-status", help="刷 root exe：adb/fastboot 连接状态")
    sub.add_parser("phone-detect", help="刷 root exe：检测手机型号版本")
    e = sub.add_parser("exec", help="在客户机执行命令（高权限，慎用）")
    e.add_argument("command")
    e.add_argument("--timeout", type=int, default=60)
    pop = sub.add_parser("popup", help="给客户弹窗")
    pop.add_argument("title")
    pop.add_argument("body")
    sub.add_parser("popup-status", help="查客户是否已点弹窗确认")
    a = p.parse_args()
    if not a.token:
        p.error("缺配对令牌：--token 或环境变量 AGENT_TOKEN")
    host = a.host.removeprefix("http://").removeprefix("https://").split("/")[0].split(":")[0]
    import ipaddress
    try:
        ip = ipaddress.ip_address(host)
        if ip not in ipaddress.ip_network("100.64.0.0/10"):
            p.error("--host 必须是组网 100.64/10 地址，拒绝把令牌发到组网外")
    except ValueError:
        if not host.endswith(".ts.net"):
            p.error("--host 必须是组网 100.x 地址或 *.ts.net 主机名")
    routes = {
        "health": ("GET", "/health", None),
        "detect": ("GET", "/detect", None),
        "debian-check": ("GET", "/install/debian/check", None),
        "debian-status": ("GET", "/install/debian/status", None),
        "phone-status": ("GET", "/phone/status", None),
        "phone-detect": ("GET", "/phone/detect", None),
        "popup-status": ("GET", "/phone/instruct/status", None),
    }
    if a.cmd == "exec":
        call(host, a.token, "POST", "/exec",
             {"cmd": a.command, "timeout_sec": a.timeout},
             timeout=a.timeout + 30)
    elif a.cmd == "popup":
        call(host, a.token, "POST", "/phone/instruct",
             {"title": a.title, "body": a.body, "confirm": "我已完成"})
    else:
        method, path, payload = routes[a.cmd]
        call(host, a.token, method, path, payload)


if __name__ == "__main__":
    main()
