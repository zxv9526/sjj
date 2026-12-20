#!/usr/bin/env python3
"""客服备用操作工具：不依赖 Muse，任何人/任何能跑终端的 AI 都能用。

前提（缺一不可）：
1. 操作者设备在客服组网内且被 ACL 放行（管理员/operator）；客户 exe 构建注入机密自动入网，客户无需任何组网操作。只聊天、没有终端的 AI 用不了。
2. 拿到客户 exe 界面显示的配对令牌（pairing token）和组网地址（100.x 或 *.ts.net 主机名）。

令牌不要写进命令行（会进 shell 历史和进程列表）。两种安全给法：
  - 环境变量：先在终端里 export AGENT_TOKEN=配对令牌（Windows PowerShell: $env:AGENT_TOKEN="配对令牌"）
  - 什么都不给：交互终端下会隐藏输入地提示粘贴令牌
--token 仍可用（脚本场景），但会打印提醒。

用法示例（Windows / macOS / Linux，Python 3，无第三方依赖）：
  python operator.py --host 100.x.x.x health
  python operator.py --host 100.x.x.x detect
  python operator.py --host 100.x.x.x debian-check
  python operator.py --host 100.x.x.x exec "whoami"
  python operator.py --host 100.x.x.x popup "标题" "请插上网线"
  python operator.py --host 100.x.x.x popup-status
  # 手机刷 root exe（同一套令牌鉴权，端口同为 8765）：
  python operator.py --host 100.x.x.x phone-status
  python operator.py --host 100.x.x.x phone-detect
  python operator.py --host 100.x.x.x phone-backup-verify --device 代号 --serial 序列号 --create-manifest  # 仅首次且确认版本一致
  python operator.py --host 100.x.x.x phone-flash-journal  # 查 journal/救援顺序

语义对齐 agent 现行接口：
- health 不验令牌（只探活）；令牌对不对要看 detect 等命令是否 401。
- 客户暂停远程控制时，detect/debian-check/exec/popup/phone-* 返回
  HTTP 200 + {"error": "remote control paused by customer"}；
  health、debian-status、popup-status 是只读状态，暂停时仍可查。
  注意 phone-root 版不同：暂停时 health/状态/journal 全部拒绝、danger 确认作废。
  本工具把顶层 error / ok=false 一律按失败退出（退出码 1），别只看退出码以外的东西。
- exec 超时 agent 上限 1800 秒，本工具 --timeout 限定 1~1800。

危险操作（Debian 安装）不在本工具里一键完成：必须先按手册走
debian-check -> dry_run -> 客户 danger 弹窗确认 -> 正式安装，
且当前版本引导写入未实现，只到 staged，不能当已刷完。
"""
import argparse
import getpass
import ipaddress
import json
import os
import re
import sys
import urllib.error
import urllib.request

MAX_BODY = 4 << 20  # agent 单次输出上限 1MB，留足余量防异常响应撑爆内存


class NoRedirect(urllib.request.HTTPRedirectHandler):
    # agent 接口不重定向；跟随重定向会把 X-Agent-Token 带到别的主机，一律拒绝。
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


OPENER = urllib.request.build_opener(NoRedirect)

HINTS = {
    "remote control paused by customer":
        "客户已暂停远程控制：请客户在 exe 界面点“恢复远程控制”后再试，不要绕过。",
    "too many concurrent exec":
        "客户机上已有 2 条远程命令在跑，等它们结束再试。",
    "adb not found":
        "客户电脑缺 adb：确认 phone-root zip 已完整解压、tools/ 与 exe 同目录。",
}


def fail(msg):
    print(msg, file=sys.stderr)
    sys.exit(1)


def call(host, token, method, path, payload=None, timeout=120):
    url = f"http://{host}:8765{path}"
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("X-Agent-Token", token)
    if data:
        req.add_header("Content-Type", "application/json")
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            body = resp.read(MAX_BODY + 1).decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        body = e.read(MAX_BODY).decode("utf-8", "replace").strip()
        print(f"HTTP {e.code}: {body}", file=sys.stderr)
        if e.code == 401:
            print("令牌不对：核对客户界面上的配对令牌，别带空格。", file=sys.stderr)
        elif e.code == 404:
            print("接口不存在：多半连错了 exe 类型（NAS 版没有 phone-*，"
                  "刷机版没有 detect/debian-*），或客户 exe 版本太旧。", file=sys.stderr)
        elif e.code in (301, 302, 303, 307, 308):
            print("对方返回重定向，已拒绝跟随（防令牌外带）：核对 --host 是不是客户组网地址。",
                  file=sys.stderr)
        sys.exit(1)
    except OSError as e:
        print(f"连不上 {url}：{e}", file=sys.stderr)
        print("先查：Tailscale 是否已连上客户组网、客户 exe 是否还开着、"
              "地址是不是组网的 100.x 地址。注意暂停远程控制不会导致连不上，"
              "连不上是网络/程序问题，不是暂停。", file=sys.stderr)
        sys.exit(1)
    if len(body.encode("utf-8", "replace")) > MAX_BODY:
        fail("响应异常过大，已截断丢弃。")
    try:
        parsed = json.loads(body)
    except json.JSONDecodeError:
        print(body)
        return
    print(json.dumps(parsed, ensure_ascii=False, indent=2))
    if isinstance(parsed, dict) and (parsed.get("error") or parsed.get("ok") is False):
        hint = HINTS.get(str(parsed.get("error", "")))
        if hint:
            print(hint, file=sys.stderr)
        sys.exit(1)


def validate_host(raw):
    host = raw.strip().removeprefix("http://").removeprefix("https://")
    host = host.split("/")[0]
    if host.count(":") == 1:  # 容忍带 :8765 尾巴
        host = host.split(":")[0]
    host = host.rstrip(".").lower()
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        # 严格主机名：防 evil.com#.ts.net 这类后缀伪装把令牌发到组网外
        if not re.fullmatch(r"[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*\.ts\.net", host):
            fail("--host 必须是组网 100.64/10 地址或 *.ts.net 主机名，拒绝把令牌发到组网外")
        return host
    if ip not in ipaddress.ip_network("100.64.0.0/10"):
        fail("--host 必须是组网 100.64/10 地址，拒绝把令牌发到组网外")
    return host


def main():
    p = argparse.ArgumentParser(description="family-nas / phone-root 客服备用操作工具")
    p.add_argument("--host", required=True, help="客户组网地址，如 100.x.x.x 或 *.ts.net 主机名")
    p.add_argument("--token", default="",
                   help="配对令牌（不推荐：会进命令历史；优先环境变量 AGENT_TOKEN 或交互输入）")
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("health", help="探活（不验令牌）")
    sub.add_parser("detect", help="NAS exe：检测硬件")
    sub.add_parser("debian-check", help="NAS exe：Debian 安装前置检查（只读）")
    sub.add_parser("debian-status", help="NAS exe：Debian 安装状态（暂停时也可查）")
    sub.add_parser("phone-status", help="刷 root exe：adb/fastboot 连接状态")
    sub.add_parser("phone-detect", help="刷 root exe：检测手机型号版本")
    bv = sub.add_parser("phone-backup-verify",
                        help="刷 root exe：校验原厂分区备份（刷入前必须通过）")
    bv.add_argument("--device", default="", help="设备代号（限定 backup/<device>_<serial>/）")
    bv.add_argument("--serial", default="", help="手机序列号")
    bv.add_argument("--partitions", default="",
                    help="逗号分隔清单，默认 boot,init_boot,vbmeta")
    bv.add_argument("--dir", default="", help="备份根目录，默认 exe 同目录 backup/")
    bv.add_argument("--create-manifest", action="store_true",
                    help="首次校验且无 manifest.json 时显式生成（须先确认备份与手机版本一致；已有 manifest 不一致时不能覆盖）")
    fj = sub.add_parser("phone-flash-journal",
                        help="刷 root exe：查刷写 journal 与回滚/救援命令顺序（只读，不执行刷机）")
    fj.add_argument("--dir", default="", help="备份目录 backup/<device>_<serial>，默认查当前校验绑定")
    e = sub.add_parser("exec", help="在客户机执行命令（高权限，慎用）")
    e.add_argument("command")
    e.add_argument("--timeout", type=int, default=60, help="秒，1~1800（agent 上限）")
    pop = sub.add_parser("popup", help="给客户弹窗")
    pop.add_argument("title")
    pop.add_argument("body")
    pop.add_argument("--confirm", default="我已完成", help="确认按钮文案")
    sub.add_parser("popup-status", help="查客户是否已点弹窗确认（暂停时也可查）")
    a = p.parse_args()

    token = a.token or os.environ.get("AGENT_TOKEN", "")
    if a.token:
        print("提醒：--token 会留在命令历史/进程列表里，下次改用 AGENT_TOKEN 环境变量或交互输入。",
              file=sys.stderr)
    if not token and sys.stdin.isatty():
        token = getpass.getpass("配对令牌（输入不回显）: ").strip()
    if not token:
        p.error("缺配对令牌：环境变量 AGENT_TOKEN、交互输入，或 --token")
    host = validate_host(a.host)

    routes = {
        "health": ("GET", "/health", None, 30),
        "detect": ("GET", "/detect", None, 120),
        "debian-check": ("GET", "/install/debian/check", None, 120),
        "debian-status": ("GET", "/install/debian/status", None, 30),
        "phone-status": ("GET", "/phone/status", None, 90),
        "phone-detect": ("GET", "/phone/detect", None, 180),
        "popup-status": ("GET", "/phone/instruct/status", None, 30),
    }
    if a.cmd == "exec":
        if not 1 <= a.timeout <= 1800:
            p.error("--timeout 须在 1~1800 秒之间（agent 上限 1800）")
        call(host, token, "POST", "/exec",
             {"cmd": a.command, "timeout_sec": a.timeout},
             timeout=a.timeout + 30)
    elif a.cmd == "popup":
        if not a.body.strip():
            p.error("弹窗内容不能为空")
        call(host, token, "POST", "/phone/instruct",
             {"title": a.title, "body": a.body, "confirm": a.confirm})
    elif a.cmd == "phone-backup-verify":
        payload = {k: v for k, v in
                   (("device", a.device), ("serial", a.serial), ("dir", a.dir)) if v}
        if a.partitions:
            payload["partitions"] = [s.strip() for s in a.partitions.split(",") if s.strip()]
        if a.create_manifest:
            payload["create_manifest"] = True
        call(host, token, "POST", "/phone/backup/verify", payload)
    elif a.cmd == "phone-flash-journal":
        path = "/phone/flash/journal"
        if a.dir:
            from urllib.parse import quote
            path += "?dir=" + quote(a.dir)
        call(host, token, "GET", path, None, timeout=60)
    else:
        method, path, payload, timeout = routes[a.cmd]
        call(host, token, method, path, payload, timeout=timeout)


if __name__ == "__main__":
    main()
