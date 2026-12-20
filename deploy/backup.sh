#!/usr/bin/env bash
# 家庭 NAS 备份：Samba 文件、Immich 照片库+数据库导出、agent 身份状态、deploy/.env。
#   sudo bash deploy/backup.sh [备份目录]     # 默认 /srv/backup
# 说明与恢复流程见 docs/BACKUP_RESTORE.md。
#
# 警告：备份包内含 deploy/.env 明文密码与 agent 状态（配对令牌/组网配置），
# 等同机密文件：包权限 600、目录 700；拷到 U 盘/移动硬盘离线保存前建议加密，
# 不要上传公开网盘、不要放进 Samba 共享目录。
# Immich 数据库只导出 SQL（pg_dump），不打包运行中的 postgres 数据目录
# （热拷贝不一致）；容器没在跑时跳过导出并在 manifest 里标注，不假装备全。
# 建议在家人不用 NAS/Immich 的时段跑；大文件备份需要 staging 临时空间，
# 同盘时用硬链接拷贝省空间，跨盘自动退回普通拷贝。
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
NAS_DIR="${NAS_DIR:-/srv/nas}"
IMMICH_LIBRARY_DIR="${IMMICH_LIBRARY_DIR:-/srv/immich/library}"
AGENT_STATE_DIR="${AGENT_STATE_DIR:-/var/lib/family-nas-agent}"
DEPLOY_DIR="${DEPLOY_DIR:-$SCRIPT_DIR}"
BACKUP_DIR="${1:-${BACKUP_DIR:-/srv/backup}}"

# ALLOW_NONROOT=1 仅供自动化测试用临时目录跑通流程，正式备份不要用。
if [ "$(id -u)" -ne 0 ] && [ "${ALLOW_NONROOT:-}" != "1" ]; then
  echo "请用 root 运行：sudo bash deploy/backup.sh" >&2
  exit 1
fi
[ -L "$BACKUP_DIR" ] && { echo "$BACKUP_DIR 是符号链接，拒绝写入，请先人工确认" >&2; exit 1; }
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

staging="$(mktemp -d)"
trap 'rm -rf "$staging"' EXIT
mkdir -p "$staging/nas" "$staging/immich-library" "$staging/agent-state"

copy_tree() { # $1=源 $2=目标；源不存在只警告并在 manifest 标注
  if [ -d "$1" ]; then
    cp -al "$1/." "$2/" 2>/dev/null || cp -a "$1/." "$2/"
    echo "已备份 $1"
  else
    echo "警告：$1 不存在，跳过（manifest 已标注）" >&2
    echo "missing: $1" >> "$staging/manifest.txt"
  fi
}

{
  echo "family-nas backup"
  echo "created: $(date '+%Y-%m-%d %H:%M:%S %z')"
  echo "host: $(hostname)"
  echo "nas_dir: $NAS_DIR"
  echo "immich_library_dir: $IMMICH_LIBRARY_DIR"
  echo "agent_state_dir: $AGENT_STATE_DIR"
  echo "contains_secrets: yes (deploy/.env + agent state)"
} > "$staging/manifest.txt"

copy_tree "$NAS_DIR" "$staging/nas"
copy_tree "$IMMICH_LIBRARY_DIR" "$staging/immich-library"
copy_tree "$AGENT_STATE_DIR" "$staging/agent-state"

if [ -f "$DEPLOY_DIR/.env" ]; then
  install -m 600 "$DEPLOY_DIR/.env" "$staging/deploy.env"
  echo "已备份 deploy/.env（机密）"
else
  echo "警告：$DEPLOY_DIR/.env 不存在，跳过" >&2
  echo "missing: deploy/.env" >> "$staging/manifest.txt"
fi

db_status="skipped"
if [ "${SKIP_DB_DUMP:-}" = "1" ]; then
  db_status="skipped-by-env"
elif command -v docker >/dev/null 2>&1 \
  && docker compose -f "$DEPLOY_DIR/docker-compose.yml" exec -T immich-db \
       pg_dump -U postgres immich > "$staging/immich-db.sql" 2>/dev/null \
  && [ -s "$staging/immich-db.sql" ]; then
  chmod 600 "$staging/immich-db.sql"
  db_status="pg_dump-ok"
  echo "已导出 Immich 数据库 SQL"
else
  rm -f "$staging/immich-db.sql"
  echo "警告：Immich 数据库未导出（容器未运行或 docker 不可用）；照片文件已备份，但恢复 Immich 需要这份 SQL" >&2
  if [ "${REQUIRE_DB_DUMP:-}" = "1" ]; then
    echo "REQUIRE_DB_DUMP=1 且数据库导出失败，中止备份" >&2
    exit 1
  fi
fi
echo "immich_db_dump: $db_status" >> "$staging/manifest.txt"

stamp="$(date '+%Y%m%d-%H%M%S')"
archive="$BACKUP_DIR/family-nas-backup-$stamp.tar.gz"
tmp_archive="$BACKUP_DIR/.family-nas-backup-$stamp.tar.gz.tmp"
tar -czf "$tmp_archive" -C "$staging" .
chmod 600 "$tmp_archive"
mv -f "$tmp_archive" "$archive"
(cd "$BACKUP_DIR" && sha256sum "$(basename "$archive")" > "$(basename "$archive").sha256")
chmod 600 "$archive.sha256"

echo "备份完成：$archive"
echo "校验文件：$archive.sha256"
echo "提醒：包内含密码与配对令牌，离线保存前建议加密；定期用 restore.sh 做恢复演练。"
