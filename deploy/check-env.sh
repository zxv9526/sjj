#!/bin/sh
# 启动前校验 deploy/.env 密码强度，避免默认/弱密码暴露 Samba 与 Immich 数据库。
set -eu
cd "$(dirname "$0")"
[ -f .env ] || { echo "缺少 deploy/.env：请复制 .env.example 并设置强密码" >&2; exit 1; }
# 只读取需要的键，不执行 .env 内容
get() { sed -n "s/^$1=//p" .env | tail -n 1 | tr -d '\r'; }
check() {
  name="$1"; value="$2"
  [ -n "$value" ] || { echo "$name 未设置" >&2; exit 1; }
  [ "${#value}" -ge 16 ] || { echo "$name 至少 16 位" >&2; exit 1; }
  case "$value" in *请改*|*ChangeMe*|*change-me*|*password*) echo "$name 不能用示例/弱密码" >&2; exit 1;; esac
  printf '%s' "$value" | grep -q '[a-z]' && printf '%s' "$value" | grep -q '[A-Z]' && printf '%s' "$value" | grep -q '[0-9]' || { echo "$name 需同时包含大写、小写字母和数字" >&2; exit 1; }
  printf '%s' "$value" | grep -q '[^A-Za-z0-9]' || { echo "$name 需包含符号" >&2; exit 1; }
  [ "$(printf '%s' "$value" | fold -w1 | sort -u | wc -l)" -ge 8 ] || { echo "$name 不同字符太少" >&2; exit 1; }
}
smb="$(get NAS_SMB_PASS)"; db="$(get IMMICH_DB_PASSWORD)"
check NAS_SMB_PASS "$smb"
check IMMICH_DB_PASSWORD "$db"
[ "$smb" != "$db" ] || { echo "NAS_SMB_PASS 与 IMMICH_DB_PASSWORD 不能相同" >&2; exit 1; }
echo ".env 密码强度校验通过"
