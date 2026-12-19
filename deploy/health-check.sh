#!/usr/bin/env bash
# Debian 小主机本机健康检查（客服经远程 exec 或客户在显示器前运行）。
# 只报状态与尾网 IP，绝不打印配对令牌/auth key（/uistatus 原文含令牌，
# 只在管道内匹配）。退出码 0=健康，1=不健康（逐项打印原因）。
#
# 注意：agent 没有主动心跳上报。客服侧“心跳”是后端/operator.py 轮询
# 尾网 8765 的 /health；本脚本是本机侧等价检查（systemd + 本地口）。
set -uo pipefail

STATE_DIR=/var/lib/family-nas-agent
fail=0
ok()   { echo "OK   $*"; }
bad()  { echo "FAIL $*"; fail=1; }
warn() { echo "WARN $*"; }

# 1) systemd：开机自启 + 正在运行（断电重启自恢复的前提）
if systemctl is-enabled --quiet family-nas-agent.service 2>/dev/null; then
  ok "family-nas-agent 已启用开机自启"
else
  bad "family-nas-agent 未启用开机自启（systemctl enable family-nas-agent）"
fi
if systemctl is-active --quiet family-nas-agent.service 2>/dev/null; then
  ok "family-nas-agent 正在运行"
else
  bad "family-nas-agent 未运行（journalctl -u family-nas-agent --no-pager -n 100）"
fi
if [ -f "$STATE_DIR/.firstboot-done" ]; then
  ok "首启已完成（.firstboot-done 存在）"
elif [ -f "$STATE_DIR/.firstboot-manual-agent" ]; then
  bad "首启停在手动装 agent（.firstboot-manual-agent）：按 deploy/family-nas-firstboot.sh 头部说明补装"
else
  warn "首启完成标记不存在：可能仍在重试（journalctl -u family-nas-firstboot --no-pager -n 100）"
fi

# 2) 状态目录与身份文件权限（只看存在/权限，不读内容）
if [ -d "$STATE_DIR" ]; then
  perm="$(stat -c %a "$STATE_DIR" 2>/dev/null || echo '?')"
  [ "$perm" = "700" ] && ok "状态目录权限 700" || bad "状态目录权限为 $perm，应为 700"
else
  bad "状态目录 $STATE_DIR 不存在"
fi
for f in hostname token; do
  if [ -f "$STATE_DIR/$f" ]; then
    perm="$(stat -c %a "$STATE_DIR/$f" 2>/dev/null || echo '?')"
    [ "$perm" = "600" ] && ok "$f 文件存在且权限 600" || bad "$f 文件权限为 $perm，应为 600"
  else
    bad "$f 文件不存在（agent 首次运行会生成，但配对令牌将与刷机前不一致）"
  fi
done
[ -x /usr/local/bin/family-nas-agent ] \
  && ok "agent 二进制存在" \
  || bad "agent 二进制 /usr/local/bin/family-nas-agent 不存在或不可执行"

# 3) 本地接口：8766/8768 /health（无机密）+ 18080 /uistatus 入网状态
if curl -fsS --max-time 5 http://127.0.0.1:8766/health >/dev/null 2>&1 \
   || curl -fsS --max-time 5 http://127.0.0.1:8768/health >/dev/null 2>&1; then
  ok "本地 /health 响应正常"
else
  bad "本地 /health 无响应（agent 进程可能未起或端口被占）"
fi
status="$(curl -fsS --max-time 5 http://127.0.0.1:18080/uistatus 2>/dev/null \
  | sed -n 's/.*"status":"\([^"]*\)".*/\1/p')"
ip="$(curl -fsS --max-time 5 http://127.0.0.1:18080/uistatus 2>/dev/null \
  | sed -n 's/.*"self_ips":\["\([^"]*\)".*/\1/p')"
if [ "$status" = "已连接成功！" ]; then
  ok "已加入组网${ip:+，尾网地址 $ip}（客服以此地址连 8765）"
else
  bad "未确认入网（UI 状态：${status:-无响应}）；查网线/DHCP、组网机密过期或非 reusable、旧同名设备冲突"
fi

# 4) 磁盘空间（NAS 数据盘满会连带 agent/日志异常）
avail_kb="$(df -Pk /var/lib/family-nas-agent 2>/dev/null | awk 'NR==2{print $4}')"
if [ -n "${avail_kb:-}" ] && [ "$avail_kb" -lt 1048576 ]; then
  bad "状态目录所在分区可用空间不足 1GB"
elif [ -n "${avail_kb:-}" ]; then
  ok "磁盘可用空间 $((avail_kb / 1024))MB"
fi

[ "$fail" -eq 0 ] && echo "结论：健康" || echo "结论：不健康，按上面 FAIL 项排查；不要删状态目录/tsnet 状态强行重连（会换身份）"
exit "$fail"
