#!/usr/bin/env bash
# 家庭 NAS 备份：Samba 文件、Immich 照片库+数据库导出、agent 身份状态、deploy/.env。
#   sudo bash deploy/backup.sh [备份目录]     # 默认 /srv/backup
# 说明与恢复流程见 docs/BACKUP_RESTORE.md。
#
# 警告：备份包内含 deploy/.env 明文密码与 agent 状态（配对令牌/组网配置），
# 等同机密文件：包权限 600、目录 700；拷到 U 盘/移动硬盘离线保存前建议加密，
# 不要上传公开网盘、不要放进 Samba 共享目录。
# Immich 数据库只导出 SQL（pg_dump --clean --if-exists，恢复导入
# 时先删旧对象再建，配合 restore 的 ON_ERROR_STOP=1 不半导入），
# 不打包运行中的 postgres 数据目录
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
# chmod 700 前先防误伤：备份目录不能是系统目录，也不能与备份源
# 互相包含（源在备份目录内会递归把备份拷进备份；备份目录在源内
# 同样递归且会把含机密的包放进 Samba 共享/agent 状态）。路径先
# 规范化（realpath -m 处理 .. 与不存在的尾段）再判包含关系。
canon() { realpath -m -- "$1" 2>/dev/null || printf '%s' "$1"; }
BACKUP_DIR="$(canon "$BACKUP_DIR")"
case "$BACKUP_DIR" in
  /|/bin|/boot|/dev|/etc|/home|/lib|/lib64|/opt|/proc|/root|/run|/sbin|/srv|/sys|/usr|/var|/var/lib)
    echo "备份目录 $BACKUP_DIR 是系统目录，拒绝 chmod 700 与写入，请指定如 /srv/backup 或 U 盘子目录" >&2; exit 1 ;;
esac
for src in "$NAS_DIR" "$IMMICH_LIBRARY_DIR" "$AGENT_STATE_DIR" "$DEPLOY_DIR"; do
  src_canon="$(canon "$src")"
  case "$src_canon/" in
    "$BACKUP_DIR"/*)
      echo "备份源 $src 在备份目录 $BACKUP_DIR 内，会递归备份，拒绝；请换备份目录" >&2; exit 1 ;;
  esac
  case "$BACKUP_DIR/" in
    "$src_canon"/*)
      echo "备份目录 $BACKUP_DIR 在备份源 $src 内，会递归且机密包可能被共享，拒绝；请换备份目录" >&2; exit 1 ;;
  esac
done
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"
# 并发锁：同一备份目录同时只跑一份，防两份 staging/tar 互相覆盖
# 或把磁盘写满。拿不到锁直接退出（不排队假装在备份）。
exec 9>"$BACKUP_DIR/.backup.lock"
if ! flock -n 9; then
  echo "已有备份正在写入 $BACKUP_DIR（.backup.lock 被占用），本次退出，请等它完成" >&2
  exit 1
fi

# staging 必须在备份目录同盘（不用 /tmp：/tmp 常是小 tmpfs，大备份会
# 填满/假成功；同盘还能硬链接省空间）。空间先查：源总大小+10% 余量
# 大于备份盘可用空间就中止，不边拷边失败留半包。
staging="$(mktemp -d "$BACKUP_DIR/.staging.XXXXXX")"
trap 'rm -rf "$staging"' EXIT
src_bytes=0
for d in "$NAS_DIR" "$IMMICH_LIBRARY_DIR" "$AGENT_STATE_DIR"; do
  if [ -d "$d" ]; then
    b="$(du -sb "$d" 2>/dev/null | awk '{print $1}')"; src_bytes=$((src_bytes + ${b:-0}))
  fi
done
avail_bytes="$(df -B1 --output=avail "$BACKUP_DIR" 2>/dev/null | tail -1 | tr -d ' ')"
if [ -n "$avail_bytes" ] && [ "$src_bytes" -gt 0 ]; then
  need_bytes=$((src_bytes + src_bytes / 10 + 104857600))
  # 硬链接同盘时实际占用远小于源大小，但 tar.gz 仍需一份空间，
  # 按源大小估算偏保守，宁可提前中止也不填满磁盘。
  if [ "$avail_bytes" -lt "$need_bytes" ]; then
    echo "备份盘可用空间不足：可用 $avail_bytes 字节，源数据约 $src_bytes 字节（需含余量 $need_bytes），中止备份" >&2
    exit 1
  fi
fi
mkdir -p "$staging/nas" "$staging/immich-library" "$staging/agent-state"

missing_sources=0
copy_tree() { # $1=源 $2=目标；源缺失默认报错中止（防假成功），
  # 确实没装该组件时显式 ALLOW_MISSING_SOURCES=1 才跳过并标注。
  if [ -d "$1" ]; then
    cp -al "$1/." "$2/" 2>/dev/null || cp -a "$1/." "$2/"
    echo "已备份 $1"
    echo "source_ok: $1 files=$(find "$2" -type f | wc -l) bytes=$(du -sb "$2" | awk '{print $1}')" >> "$staging/manifest.txt"
  else
    missing_sources=$((missing_sources + 1))
    echo "missing: $1" >> "$staging/manifest.txt"
    if [ "${ALLOW_MISSING_SOURCES:-}" = "1" ]; then
      echo "警告：$1 不存在，ALLOW_MISSING_SOURCES=1 跳过（manifest 已标注）" >&2
    else
      echo "错误：备份源 $1 不存在，中止备份（不生成假成功包）；确认未装该组件时用 ALLOW_MISSING_SOURCES=1" >&2
      exit 1
    fi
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
  echo "missing: deploy/.env" >> "$staging/manifest.txt"
  if [ "${ALLOW_MISSING_SOURCES:-}" = "1" ]; then
    echo "警告：$DEPLOY_DIR/.env 不存在，ALLOW_MISSING_SOURCES=1 跳过" >&2
  else
    echo "错误：$DEPLOY_DIR/.env 不存在，中止备份（恢复时无密码配置等于假成功）；确认无 .env 时用 ALLOW_MISSING_SOURCES=1" >&2
    exit 1
  fi
fi
# agent 身份状态为空 = 包里没有配对令牌/组网配置，恢复后连不上，报错。
if [ -z "$(find "$staging/agent-state" -type f -print -quit)" ] && [ "${ALLOW_MISSING_SOURCES:-}" != "1" ]; then
  echo "错误：agent 状态目录为空（$AGENT_STATE_DIR 无文件），中止备份（防假成功）" >&2
  exit 1
fi

db_status="skipped"
if [ "${SKIP_DB_DUMP:-}" = "1" ]; then
  db_status="skipped-by-env"
elif command -v docker >/dev/null 2>&1 \
  && docker compose -f "$DEPLOY_DIR/docker-compose.yml" exec -T immich-db \
       pg_dump -U postgres --clean --if-exists immich > "$staging/immich-db.sql" 2>/dev/null \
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

# 符号链接不进包：restore.sh 拒绝 symlink/hardlink 条目（防链接
# 逃逸到目标外），源里有链接时在这里明确中止，不生成恢复不了的包。
if [ -n "$(find "$staging" -type l -print -quit)" ]; then
  echo "错误：备份源含符号链接（如 $(find "$staging" -type l -print -quit)），中止备份；请把链接换成实文件或移走后重试" >&2
  exit 1
fi
# manifest 校验面：逐文件 SHA256 清单进包，恢复时逐文件复核。
# 先把 manifest.txt 写定稿（含文件总数）再生成清单，否则清单里
# manifest.txt 的哈希与定稿后的内容对不上，恢复逐文件校验必失败。
file_count="$(find "$staging" -type f ! -name manifest-files.txt | wc -l)"
echo "files_total: $file_count" >> "$staging/manifest.txt"
echo "missing_sources: $missing_sources" >> "$staging/manifest.txt"
(cd "$staging" && find . -type f ! -name manifest-files.txt -print0 | sort -z | xargs -0 sha256sum > manifest-files.txt)
listed_count="$(wc -l < "$staging/manifest-files.txt")"
if [ "$listed_count" -ne "$file_count" ]; then
  echo "错误：manifest-files.txt 条数 $listed_count 与文件数 $file_count 不一致，中止备份" >&2
  exit 1
fi
if [ "$file_count" -lt 2 ]; then
  echo "错误：staging 几乎为空（$file_count 个文件），中止备份（防假成功）" >&2
  exit 1
fi

stamp="$(date '+%Y%m%d-%H%M%S')"
# 归档名防同秒覆盖：带 PID 且已存在就加序号，绝不覆盖上一份备份。
archive="$BACKUP_DIR/family-nas-backup-$stamp-$$.tar.gz"
n=1
while [ -e "$archive" ] || [ -e "$archive.sha256" ]; do
  archive="$BACKUP_DIR/family-nas-backup-$stamp-$$-$n.tar.gz"
  n=$((n + 1))
done
tmp_archive="$(mktemp "$BACKUP_DIR/.family-nas-backup.XXXXXX.tmp")"
# --hard-dereference：源内硬链接文件逐个存实内容，包里不出现
# hardlink 条目（restore 拒绝 hardlink 条目防链接逃逸）。
tar --hard-dereference -czf "$tmp_archive" -C "$staging" .
chmod 600 "$tmp_archive"
mv -n "$tmp_archive" "$archive"
[ ! -e "$tmp_archive" ] && [ -f "$archive" ] || { echo "错误：归档 $archive 已存在未覆盖，中止" >&2; rm -f "$tmp_archive"; exit 1; }
(cd "$BACKUP_DIR" && sha256sum "$(basename "$archive")" > "$(basename "$archive").sha256")
chmod 600 "$archive.sha256"
# 成功前自检：归档可列、含 manifest 与逐文件清单、sha256 文件可验。
# 任一失败删掉坏包并报错，绝不报“备份完成”。
if ! tar -tzf "$archive" > "$staging/.tar-list" 2>/dev/null \
  || ! grep -q 'manifest\.txt$' "$staging/.tar-list" \
  || ! grep -q 'manifest-files\.txt$' "$staging/.tar-list" \
  || ! (cd "$BACKUP_DIR" && sha256sum -c "$(basename "$archive").sha256" >/dev/null); then
  echo "错误：备份包自检失败（tar 清单/manifest/sha256），删除坏包并中止" >&2
  rm -f "$archive" "$archive.sha256"
  exit 1
fi

echo "备份完成：$archive"
echo "校验文件：$archive.sha256"
echo "提醒：包内含密码与配对令牌，离线保存前建议加密；定期用 restore.sh 做恢复演练。"
