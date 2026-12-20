#!/bin/sh
# 启动前校验 deploy/.env 密码强度，避免默认/弱密码暴露 Samba 与 Immich 数据库。
set -eu
cd "$(dirname "$0")"
[ -f .env ] || { echo "缺少 deploy/.env：请复制 .env.example 并设置强密码" >&2; exit 1; }
# .env 含明文密码，权限必须 600（stat 在 GNU/BusyBox 上格式不同，取不到就跳过）
perm="$(stat -c %a .env 2>/dev/null || stat -f %Lp .env 2>/dev/null || echo '')"
case "$perm" in
  ''|600|400) ;;
  *) echo "deploy/.env 权限为 $perm，请先 chmod 600 deploy/.env" >&2; exit 1 ;;
esac
# 只读取需要的键，不执行 .env 内容；同名键重复时 compose 取值不确定，直接拒绝
get() {
  count="$(grep -c "^$1=" .env || true)"
  [ "$count" -le 1 ] || { echo "$1 在 .env 里重复出现 $count 次，请只保留一行" >&2; exit 1; }
  sed -n "s/^$1=//p" .env | tr -d '\r'
}
check() {
  name="$1"; value="$2"
  [ -n "$value" ] || { echo "$name 未设置" >&2; exit 1; }
  [ "${#value}" -ge 16 ] || { echo "$name 至少 16 位" >&2; exit 1; }
  # $ # 引号 反斜杠 空格会被 compose 插值/注释/转义改掉，实际密码与填写不一致，禁用
  case "$value" in
    *'$'*|*'#'*|*'"'*|*"'"*|*'\'*|*' '*)
      echo "$name 不能含 \$ # 引号 反斜杠 空格（会被 docker compose 改写）" >&2; exit 1 ;;
  esac
  lower="$(printf '%s' "$value" | tr 'A-Z' 'a-z')"
  case "$lower" in *请改*|*changeme*|*change-me*|*password*|*qwerty*|*123456*)
    echo "$name 不能用示例/弱密码" >&2; exit 1;; esac
  printf '%s' "$value" | grep -q '[a-z]' && printf '%s' "$value" | grep -q '[A-Z]' && printf '%s' "$value" | grep -q '[0-9]' || { echo "$name 需同时包含大写、小写字母和数字" >&2; exit 1; }
  printf '%s' "$value" | grep -q '[^A-Za-z0-9]' || { echo "$name 需包含符号" >&2; exit 1; }
  [ "$(printf '%s' "$value" | fold -w1 | sort -u | wc -l)" -ge 8 ] || { echo "$name 不同字符太少" >&2; exit 1; }
}
smb="$(get NAS_SMB_PASS)"; db="$(get IMMICH_DB_PASSWORD)"; user="$(get NAS_SMB_USER)"
check NAS_SMB_PASS "$smb"
check IMMICH_DB_PASSWORD "$db"
[ "$smb" != "$db" ] || { echo "NAS_SMB_PASS 与 IMMICH_DB_PASSWORD 不能相同" >&2; exit 1; }
if [ -n "$user" ]; then
  case "$user" in
    root|admin|administrator) echo "NAS_SMB_USER 不要用 $user" >&2; exit 1 ;;
    *[!a-z0-9_-]*|[0-9-]*) echo "NAS_SMB_USER 只能用小写字母/数字/下划线/连字符且不以数字或连字符开头" >&2; exit 1 ;;
  esac
fi
# 可选键校验：端口绑定地址与镜像覆盖。写错了宁可启动前失败，
# 也不要静默绑到所有网卡或拉到浮动 tag 的镜像。
bind_addr="$(get BIND_ADDR)"
if [ -n "$bind_addr" ]; then
  # 只接受 IPv4 点分四段（compose 端口绑定语法）；每段 0-255 由 awk 核对
  printf '%s' "$bind_addr" | grep -Eq '^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$' \
    || { echo "BIND_ADDR 必须是 IPv4 地址（如 127.0.0.1 或小主机局域网 IP），当前值不合法" >&2; exit 1; }
  printf '%s' "$bind_addr" | awk -F. '{ for (i=1;i<=4;i++) if ($i>255) exit 1 }' \
    || { echo "BIND_ADDR 每段必须在 0-255 之间" >&2; exit 1; }
  [ "$bind_addr" = "0.0.0.0" ] \
    && echo "警告：BIND_ADDR=0.0.0.0 表示 Samba/Immich 绑定所有网卡，确认路由器没有端口转发到公网" >&2
fi
# 镜像覆盖（*_IMAGE）只许用 digest 钉版（name@sha256:<64位hex>），
# 不许用浮动 tag 覆盖 compose 里已钉的版本；digest 必须在能联网的
# 机器上实拉后抄录（docker images --digests），不要凭记忆填写。
for key in SAMBA_IMAGE VALKEY_IMAGE IMMICH_DB_IMAGE IMMICH_SERVER_IMAGE; do
  value="$(get "$key")"
  [ -n "$value" ] || continue
  case "$value" in
    *@sha256:*) ;;
    *) echo "$key 覆盖镜像必须用 digest 钉版（name@sha256:<64位hex>），不要用 tag" >&2; exit 1 ;;
  esac
  digest="${value##*@sha256:}"
  { [ "${#digest}" -eq 64 ] && printf '%s' "$digest" | grep -Eq '^[0-9a-f]{64}$'; } \
    || { echo "$key 的 sha256 digest 必须是 64 位小写 hex" >&2; exit 1; }
  case "$value" in
    *' '*|*'$'*|*'#'*|*'"'*|*"'"*)
      echo "$key 不能含空格 \$ # 引号" >&2; exit 1 ;;
  esac
done
immich_version="$(get IMMICH_VERSION)"
if [ -n "$immich_version" ]; then
  printf '%s' "$immich_version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' \
    || { echo "IMMICH_VERSION 必须是具体版本（如 v1.132.3），不要用 latest" >&2; exit 1; }
fi
echo ".env 密码强度校验通过"
