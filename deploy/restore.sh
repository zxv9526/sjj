#!/usr/bin/env bash
# 家庭 NAS 恢复：把 deploy/backup.sh 的备份包恢复到本机。
#   sudo bash deploy/restore.sh 备份包.tar.gz          # 只看清单，不写任何文件
#   sudo bash deploy/restore.sh --yes 备份包.tar.gz    # 确认后真正恢复（覆盖现有数据）
# 说明见 docs/BACKUP_RESTORE.md。只恢复自己机器的备份包，不要用来源不明的包。
#
# 恢复范围：/srv/nas、/srv/immich/library、agent 状态目录、deploy/.env。
# Immich 数据库 SQL 默认只落盘不自动导入（导入会覆盖现有库且对版本敏感），
# 确认要导入时加 RESTORE_DB=1 且 immich-db 容器在运行。
# 恢复不会自动启动服务：完成后按输出提示跑 check-env / up.sh / health-check。
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
NAS_DIR="${NAS_DIR:-/srv/nas}"
IMMICH_LIBRARY_DIR="${IMMICH_LIBRARY_DIR:-/srv/immich/library}"
AGENT_STATE_DIR="${AGENT_STATE_DIR:-/var/lib/family-nas-agent}"
DEPLOY_DIR="${DEPLOY_DIR:-$SCRIPT_DIR}"

yes=0
archive=""
for arg in "$@"; do
  case "$arg" in
    --yes) yes=1 ;;
    -*) echo "未知参数：$arg（用法：restore.sh [--yes] 备份包.tar.gz）" >&2; exit 2 ;;
    *) archive="$arg" ;;
  esac
done
[ -n "$archive" ] && [ -f "$archive" ] || {
  echo "用法：sudo bash deploy/restore.sh [--yes] 备份包.tar.gz" >&2; exit 2; }

# ALLOW_NONROOT=1 仅供自动化测试用临时目录跑通流程，正式恢复不要用。
if [ "$(id -u)" -ne 0 ] && [ "${ALLOW_NONROOT:-}" != "1" ]; then
  echo "请用 root 运行：sudo bash deploy/restore.sh --yes $archive" >&2
  exit 1
fi

# 有校验文件必须先验哈希；没有就明确警告（包可能被改过/拷坏）。
if [ -f "$archive.sha256" ]; then
  (cd "$(dirname "$archive")" && sha256sum -c "$(basename "$archive").sha256")
else
  echo "警告：没有 $archive.sha256 校验文件，无法确认包完整性" >&2
fi

# 拒绝绝对路径与 ../ 穿越条目，防恶意/损坏包写到目标目录外。
entries="$(tar -tzf "$archive")"
if printf '%s\n' "$entries" | grep -Eq '(^/|(^|/)\.\.(/|$))'; then
  echo "备份包含绝对路径或 ../ 条目，拒绝恢复" >&2
  exit 1
fi
printf '%s\n' "$entries" | grep -q 'manifest\.txt' || {
  echo "备份包里没有 manifest.txt，不像 backup.sh 的产物，拒绝恢复" >&2; exit 1; }

echo "=== 备份清单 manifest ==="
tar -xzOf "$archive" ./manifest.txt 2>/dev/null || tar -xzOf "$archive" manifest.txt
echo "========================="

if [ "$yes" -ne 1 ]; then
  echo "以上为预览，未写入任何文件。确认恢复（覆盖 $NAS_DIR、$IMMICH_LIBRARY_DIR、"
  echo "$AGENT_STATE_DIR、$DEPLOY_DIR/.env）请重跑并加 --yes。"
  exit 0
fi

for d in "$NAS_DIR" "$IMMICH_LIBRARY_DIR" "$AGENT_STATE_DIR" "$DEPLOY_DIR"; do
  [ -L "$d" ] && { echo "$d 是符号链接，拒绝恢复写入，请先人工确认" >&2; exit 1; }
done

staging="$(mktemp -d)"
trap 'rm -rf "$staging"' EXIT
tar -xzf "$archive" -C "$staging"

restore_tree() { # $1=包内目录 $2=目标目录
  if [ -d "$staging/$1" ]; then
    mkdir -p "$2"
    cp -a "$staging/$1/." "$2/"
    echo "已恢复 $2"
  else
    echo "警告：包内没有 $1，跳过 $2" >&2
  fi
}
restore_tree nas "$NAS_DIR"
restore_tree immich-library "$IMMICH_LIBRARY_DIR"
restore_tree agent-state "$AGENT_STATE_DIR"
chmod 700 "$AGENT_STATE_DIR" 2>/dev/null || true
for f in hostname token tailscale.json; do
  [ -f "$AGENT_STATE_DIR/$f" ] && chmod 600 "$AGENT_STATE_DIR/$f"
done

if [ -f "$staging/deploy.env" ]; then
  if [ -f "$DEPLOY_DIR/.env" ]; then
    install -m 600 "$DEPLOY_DIR/.env" "$DEPLOY_DIR/.env.pre-restore"
    echo "现有 deploy/.env 已另存为 .env.pre-restore"
  fi
  install -m 600 "$staging/deploy.env" "$DEPLOY_DIR/.env"
  echo "已恢复 deploy/.env（600）"
fi

if [ -f "$staging/immich-db.sql" ]; then
  install -m 600 "$staging/immich-db.sql" "$DEPLOY_DIR/immich-db-restore.sql"
  echo "Immich 数据库 SQL 已落盘：$DEPLOY_DIR/immich-db-restore.sql"
  if [ "${RESTORE_DB:-}" = "1" ]; then
    echo "RESTORE_DB=1：导入数据库（覆盖现有 immich 库）..."
    docker compose -f "$DEPLOY_DIR/docker-compose.yml" exec -T immich-db \
      psql -U postgres -d immich < "$DEPLOY_DIR/immich-db-restore.sql"
    echo "数据库导入完成"
  else
    echo "未自动导入。确认 Immich 版本与备份时一致、且要覆盖现有库后，手动执行："
    echo "  docker compose -f deploy/docker-compose.yml exec -T immich-db psql -U postgres -d immich < deploy/immich-db-restore.sql"
  fi
else
  echo "警告：包内没有 Immich 数据库 SQL（备份时未导出），Immich 只能恢复照片文件" >&2
fi

echo "恢复完成。下一步："
echo "  1) sh deploy/check-env.sh"
echo "  2) sudo bash deploy/up.sh（带 Immich 加 --profile immich up -d）"
echo "  3) systemctl restart family-nas-agent && bash deploy/health-check.sh"
