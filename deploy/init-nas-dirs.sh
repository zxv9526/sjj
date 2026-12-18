#!/usr/bin/env bash
# 初始化 Debian NAS 小主机上的持久化目录与权限
set -euo pipefail

mkdir -p /srv/nas /srv/immich/library /srv/immich/postgres /srv/chat
chown -R 1000:1000 /srv/nas /srv/chat

echo "已初始化目录："
ls -ld /srv/nas /srv/immich /srv/immich/library /srv/immich/postgres /srv/chat
