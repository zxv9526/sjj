#!/usr/bin/env bash
# 启动 NAS 服务的唯一推荐入口：先过 check-env 强密码门禁，再 docker compose。
#   sudo bash deploy/up.sh                          # 基础 NAS（Samba）
#   sudo bash deploy/up.sh --profile immich up -d   # 带 Immich
# 无参数等价于 up -d；有参数原样透传给 docker compose。
# compose 里的 env-check 服务是第二道门禁，直接 docker compose up 也绕不过
# 弱密码（除非 --no-deps，那是违规操作，不要用）。
set -euo pipefail
cd "$(dirname "$0")"
sh check-env.sh
if [ "$#" -eq 0 ]; then
  exec docker compose up -d
fi
exec docker compose "$@"
