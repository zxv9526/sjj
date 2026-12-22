#!/usr/bin/env bash
# Debian 首启/救援：安装 Linux agent、恢复身份（hostname/配对令牌）、
# 启用 systemd 开机自启，并做本机健康检查后才写完成标记。
#
# 两种用法：
# 1) 自动刷机路径：preseed late_command 已把等价脚本嵌入目标系统
#    （agent/install_debian.go 的 buildFirstbootScript），本文件是其
#    deploy/ 侧的独立版，供 agent_url 为空、首启失败、U 盘救援后手动补装。
# 2) 手动/救援路径（在 Debian 上以 root 运行，参数走环境变量，
#    机密绝不进命令行/进程列表）：
#      install -m 0700 deploy/family-nas-firstboot.sh /usr/local/sbin/
#      install -m 0644 deploy/family-nas-firstboot.service /etc/systemd/system/
#      # /etc/family-nas-firstboot.env（chmod 600）写 AGENT_URL/AGENT_SHA256，
#      # 或离线拷贝二进制时写 AGENT_BIN_SRC/AGENT_SHA256；
#      # 如需延续刷机前身份，再写 CARRY_DIR（内含 hostname/token/tailscale.json）
#      # 或 PAIRING_TOKEN_FILE（文件内容为 32 位 hex 配对令牌）。
#      systemctl daemon-reload && systemctl enable --now family-nas-firstboot
#    也可直接：AGENT_URL=... AGENT_SHA256=... bash deploy/family-nas-firstboot.sh
#
# 环境变量：
#   AGENT_URL          Linux agent 下载地址（与 AGENT_SHA256 成对）。
#                      二进制内嵌组网机密，只用短时签名 URL，勿公开长期托管。
#   AGENT_BIN_SRC      本地 agent 二进制路径（U 盘离线拷贝，与 AGENT_URL 二选一，
#                      同样必须配 AGENT_SHA256 校验）。
#   AGENT_SHA256       agent 二进制 64 位 hex SHA256（同批构建 SHA256SUMS.txt）。
#   CARRY_DIR          可选：含 hostname/token/tailscale.json 的目录，复制进状态目录。
#   PAIRING_TOKEN_FILE 可选：配对令牌文件（32 位 hex），写入状态目录 token（0600）。
#   HOSTNAME_VALUE     可选：tailnet hostname（非机密），写入状态目录 hostname（0600）。
#   HEALTH_TIMEOUT_SEC 健康检查等待秒数，默认 180。
#   ROOT_PREFIX        仅供测试：所有目标路径加前缀且跳过 systemctl/健康检查。
#
# 幂等：可重复运行。已完成且服务健康时直接退出；下载/校验/健康检查
# 失败时非零退出且不写完成标记，由 systemd Restart=on-failure 或下次
# 开机重试。日志只记动作与尾网 IP，不记令牌/auth key/完整下载 URL。
set -euo pipefail
umask 077

ROOT_PREFIX="${ROOT_PREFIX:-}"
STATE_DIR="${ROOT_PREFIX}/var/lib/family-nas-agent"
AGENT_BIN="${ROOT_PREFIX}/usr/local/bin/family-nas-agent"
UNIT_PATH="${ROOT_PREFIX}/etc/systemd/system/family-nas-agent.service"
DONE_MARKER="$STATE_DIR/.firstboot-done"
MANUAL_MARKER="$STATE_DIR/.firstboot-manual-agent"
HEALTH_TIMEOUT_SEC="${HEALTH_TIMEOUT_SEC:-180}"

log() { echo "family-nas-firstboot: $*"; }
die() { echo "family-nas-firstboot: 错误：$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "请用 root 运行：sudo bash deploy/family-nas-firstboot.sh"
case "$HEALTH_TIMEOUT_SEC" in
  ''|*[!0-9]*) die "HEALTH_TIMEOUT_SEC 必须是正整数秒" ;;
esac
[ "$HEALTH_TIMEOUT_SEC" -ge 10 ] || die "HEALTH_TIMEOUT_SEC 至少 10 秒"

# 目标路径是符号链接时拒绝跟随写入，避免机密/二进制落到别处。
for p in "$STATE_DIR" "$AGENT_BIN" "$UNIT_PATH"; do
  [ -L "$p" ] && die "$p 是符号链接，拒绝写入，请先人工确认"
done

sha256_of() { sha256sum "$1" | awk '{print $1}'; }

valid_sha256() {
  [ "${#1}" -eq 64 ] && printf '%s' "$1" | grep -Eq '^[0-9a-fA-F]{64}$'
}

# 原子写机密文件：临时文件 0600 + rename，内容不进日志。
write_secret_file() { # $1=目标 $2=源文件
  local tmp="$1.tmp.$$"
  install -m 0600 "$2" "$tmp"
  mv -f "$tmp" "$1"
  chmod 0600 "$1"
}

write_secret_value() { # $1=目标 $2=值（调用方保证不回显）
  local tmp="$1.tmp.$$"
  printf '%s' "$2" > "$tmp"
  chmod 0600 "$tmp"
  mv -f "$tmp" "$1"
}

# 本机健康检查：服务 active + 本地聊天口 /health + /healthz 已入网。
# /healthz 无机密（ok/connected/tailnet_ip），裸 curl 即可，不碰令牌。
health_check_once() {
  systemctl is-active --quiet family-nas-agent.service || return 1
  curl -fsS --max-time 5 http://127.0.0.1:8766/health >/dev/null 2>&1 \
    || curl -fsS --max-time 5 http://127.0.0.1:8768/health >/dev/null 2>&1 \
    || return 1
  local hz ip
  hz="$(curl -fsS --max-time 5 http://127.0.0.1:18080/healthz 2>/dev/null)" || return 1
  printf '%s' "$hz" | grep -q '"connected":true' || return 1
  ip="$(printf '%s' "$hz" | sed -n 's/.*"tailnet_ip":"\([^"]*\)".*/\1/p')"
  log "健康检查通过：agent 已入网${ip:+，尾网地址 $ip}（客服用此地址+原配对令牌注册后端）"
}

wait_healthy() {
  local waited=0
  while [ "$waited" -lt "$HEALTH_TIMEOUT_SEC" ]; do
    if health_check_once; then
      return 0
    fi
    sleep 5
    waited=$((waited + 5))
  done
  return 1
}

mkdir -p "$STATE_DIR" "$(dirname "$AGENT_BIN")" "$(dirname "$UNIT_PATH")"
chmod 0700 "$STATE_DIR"
# umask 077 会把新建的系统目录建成 700；标准目录恢复 755（已存在目录不受影响的也无妨）。
chmod 0755 "$(dirname "$AGENT_BIN")" "$(dirname "$UNIT_PATH")"

# 已完成且健康：断电重启后 firstboot 单元被 ConditionPathExists 跳过，
# 手动重跑到这里也直接退出，不打断正在服务的 agent。
if [ -z "$ROOT_PREFIX" ] && [ -f "$DONE_MARKER" ] && health_check_once; then
  log "已完成且 agent 健康，无需重复安装"
  exit 0
fi

# 1) 先落身份配置：即使后面下载失败，hostname/token 也不丢，
#    手动补装二进制后仍以同一身份回连。
if [ -n "${CARRY_DIR:-}" ]; then
  [ -d "$CARRY_DIR" ] || die "CARRY_DIR 不存在：$CARRY_DIR"
  for f in hostname token tailscale.json; do
    if [ -f "$CARRY_DIR/$f" ]; then
      [ -L "$CARRY_DIR/$f" ] && die "$CARRY_DIR/$f 是符号链接，拒绝复制"
      write_secret_file "$STATE_DIR/$f" "$CARRY_DIR/$f"
      log "已恢复 $f 到状态目录（0600）"
    fi
  done
fi
if [ -n "${PAIRING_TOKEN_FILE:-}" ]; then
  [ -f "$PAIRING_TOKEN_FILE" ] || die "PAIRING_TOKEN_FILE 不存在"
  token_value="$(tr -d '[:space:]' < "$PAIRING_TOKEN_FILE")"
  printf '%s' "$token_value" | grep -Eq '^[0-9a-fA-F]{32}$' \
    || die "配对令牌格式无效（应为 32 位 hex），拒绝写入"
  write_secret_value "$STATE_DIR/token" "$token_value"
  unset token_value
  log "已写入配对令牌到状态目录（0600）"
fi
if [ -n "${HOSTNAME_VALUE:-}" ]; then
  printf '%s' "$HOSTNAME_VALUE" | grep -Eq '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' \
    || die "HOSTNAME_VALUE 格式无效（小写字母/数字/连字符）"
  write_secret_value "$STATE_DIR/hostname" "$HOSTNAME_VALUE"
  log "已写入 hostname 到状态目录（0600）"
fi
# 状态目录内已有身份文件一律收紧权限（不读内容）。
for f in hostname token tailscale.json; do
  [ -f "$STATE_DIR/$f" ] && chmod 0600 "$STATE_DIR/$f"
done

# 2) 安装 agent 二进制：URL 下载或本地拷贝都必须 SHA256 校验；
#    已装二进制哈希一致时跳过，避免重试时打断已入网的 agent。
AGENT_URL="${AGENT_URL:-}"
AGENT_BIN_SRC="${AGENT_BIN_SRC:-}"
AGENT_SHA256="$(printf '%s' "${AGENT_SHA256:-}" | tr 'A-F' 'a-f')"
if [ -n "$AGENT_URL" ] && [ -n "$AGENT_BIN_SRC" ]; then
  die "AGENT_URL 与 AGENT_BIN_SRC 只能给一个"
fi
if [ -n "$AGENT_URL" ] || [ -n "$AGENT_BIN_SRC" ]; then
  valid_sha256 "$AGENT_SHA256" || die "必须提供 64 位 hex 的 AGENT_SHA256（同批构建 SHA256SUMS.txt）"
  if [ -f "$AGENT_BIN" ] && [ "$(sha256_of "$AGENT_BIN")" = "$AGENT_SHA256" ]; then
    log "agent 二进制已安装且 SHA256 一致，跳过下载"
  else
    tmp_bin="$(mktemp "$(dirname "$AGENT_BIN")/.family-nas-agent.XXXXXX")"
    trap 'rm -f "$tmp_bin"' EXIT
    if [ -n "$AGENT_URL" ]; then
      case "$AGENT_URL" in
        http://*|https://*) ;;
        *) die "AGENT_URL 必须是 http/https" ;;
      esac
      log "下载 agent 二进制（URL 不记日志）"
      case "$AGENT_URL" in
        https://*) proto_redir='=https' ;;
        *) proto_redir='=http,https' ;;
      esac
      curl -fL --proto '=http,https' --proto-redir "$proto_redir" \
        --retry 3 --retry-delay 5 --connect-timeout 15 --max-time 600 \
        -o "$tmp_bin" "$AGENT_URL"
    else
      [ -f "$AGENT_BIN_SRC" ] || die "AGENT_BIN_SRC 不存在：$AGENT_BIN_SRC"
      install -m 0755 "$AGENT_BIN_SRC" "$tmp_bin"
    fi
    [ "$(sha256_of "$tmp_bin")" = "$AGENT_SHA256" ] \
      || die "agent SHA256 校验失败，拒绝安装（核对是否同批构建产物）"
    chmod 0755 "$tmp_bin"
    mv -f "$tmp_bin" "$AGENT_BIN"
    trap - EXIT
    log "agent 二进制已安装且 SHA256 校验通过"
  fi
elif [ -x "$AGENT_BIN" ]; then
  log "未给 AGENT_URL/AGENT_BIN_SRC，沿用已安装的 $AGENT_BIN"
else
  # 无二进制来源：配置已落盘，写手动标记并明确失败，不假装完成。
  touch "$MANUAL_MARKER"; chmod 0600 "$MANUAL_MARKER"
  die "没有 agent 二进制来源：请在 /etc/family-nas-firstboot.env 设置 AGENT_URL+AGENT_SHA256（短时签名 URL）或 AGENT_BIN_SRC+AGENT_SHA256（U 盘拷贝）后重跑；身份配置已保留在 $STATE_DIR"
fi

# 3) 写 systemd unit（与 deploy/family-nas-agent.service 保持一致：
#    开机自启、Restart=always、状态目录 0700、不带 -hostname 读持久身份）。
cat > "$UNIT_PATH" <<'UNIT_EOF'
[Unit]
Description=Family NAS agent
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0
[Service]
StateDirectory=family-nas-agent
StateDirectoryMode=0700
ExecStart=/usr/local/bin/family-nas-agent -state /var/lib/family-nas-agent
UMask=0077
PrivateTmp=true
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
UNIT_EOF
chmod 0644 "$UNIT_PATH"

if [ -n "$ROOT_PREFIX" ]; then
  log "ROOT_PREFIX 测试模式：跳过 systemctl 与健康检查，不写完成标记"
  exit 0
fi

systemctl daemon-reload
systemctl enable family-nas-agent.service
# 已在运行且健康则不重启（重试路径不打断已入网 agent）；否则 restart 拉起。
if health_check_once; then
  log "agent 已在运行且健康，不重启"
else
  systemctl restart family-nas-agent.service
  log "agent 服务已启用并启动，等待入网健康检查（最多 ${HEALTH_TIMEOUT_SEC}s）"
  if ! wait_healthy; then
    echo "family-nas-firstboot: 健康检查超时，agent 未确认入网；不写完成标记，将重试。排查：journalctl -u family-nas-agent -u family-nas-firstboot --no-pager -n 100；查网线/DHCP、组网机密是否过期或非 reusable、hostname 是否与旧设备冲突。" >&2
    exit 1
  fi
fi

rm -f "$MANUAL_MARKER"
touch "$DONE_MARKER"
chmod 0600 "$DONE_MARKER"
log "完成：family-nas-agent 已开机自启（Restart=always），断电重启自动恢复"
