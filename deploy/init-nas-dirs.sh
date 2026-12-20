#!/usr/bin/env bash
# 初始化 Debian NAS 小主机上的持久化目录与权限（幂等，可重复运行）
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "请用 root 运行：sudo bash deploy/init-nas-dirs.sh" >&2
  exit 1
fi

# 目标路径若是符号链接，拒绝跟随写入，避免把权限改到别处
for d in /srv/nas /srv/immich /srv/immich/library /srv/immich/postgres /srv/chat /srv/backup; do
  if [ -L "$d" ]; then
    echo "$d 是符号链接，拒绝初始化，请先人工确认" >&2
    exit 1
  fi
done

mkdir -p /srv/nas /srv/immich/library /srv/immich/postgres /srv/chat /srv/backup

# 只调整顶层目录归属/权限，不递归 chown 客户已有文件（慢且会改掉原有归属）。
# Samba 容器以 UID/GID 1000 访问 /srv/nas；Immich 数据库目录只许 root/容器进。
chown 1000:1000 /srv/nas /srv/chat
chmod 750 /srv/nas /srv/chat /srv/immich /srv/immich/library
# 备份包含密码与配对令牌，只许 root 进，且不在 Samba 共享目录内
chmod 700 /srv/immich/postgres /srv/backup

echo "已初始化目录："
ls -ld /srv/nas /srv/immich /srv/immich/library /srv/immich/postgres /srv/chat /srv/backup
