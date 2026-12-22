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
# 恢复前先停服务（docker compose + family-nas-agent），防服务在
# 覆盖文件/数据库时继续写入；停不掉就中止，人工停好后加
# CONFIRM_SERVICES_STOPPED=1 再跑。包内逐文件 SHA256 清单
# （manifest-files.txt）必须全对才恢复，symlink/hardlink 条目拒绝。
# 覆盖任何目标前先做恢复前快照（当前 NAS/照片库/agent 状态/.env，
# 同盘硬链接优先）：快照失败就中止、目标原样不动。快照默认落在
# NAS_DIR 父目录 pre-restore-<时间>-<PID>/（700，含机密），可用
# PRE_RESTORE_SNAPSHOT_DIR 指定；恢复后保留，核对无误再人工删除。
# 硬链接快照的边界：被恢复覆盖的文件会换新 inode、快照内容不变，
# 但恢复包里没有的现存文件与快照共享 inode，恢复后原地修改它们
# 会连带改快照；要冻结的完整快照加 PRE_RESTORE_SNAPSHOT_COPY=1
# 强制普通拷贝（占一份完整空间）。
# RESTORE_DB=1 时导入前另对当前数据库 pg_dump 进快照，导出失败
# 不导入。快照是人工回滚素材，不是自动回滚：回滚需停服务后把
# 快照内容拷回（恢复新增的文件需人工清，见 docs/BACKUP_RESTORE.md）。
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
# 拒绝 symlink/hardlink 与特殊文件条目：链接目标可逃逸到目标目录
# 外（解包后 cp 也会跟随），backup.sh 正常产物只有普通文件/目录。
# tar -tv 首字符：-=普通文件 d=目录 l=symlink h=hardlink 其余特殊。
if tar -tvzf "$archive" | grep -Ev '^[d-]'; then
  echo "备份包含 symlink/hardlink/特殊文件条目（见上），拒绝恢复" >&2
  exit 1
fi
# 重复条目拒绝：后一条覆盖前一条可绕过逐文件清单核对。
dup_entries="$(printf '%s\n' "$entries" | sort | uniq -d)"
if [ -n "$dup_entries" ]; then
  echo "备份包含重复条目，拒绝恢复：$dup_entries" >&2
  exit 1
fi
printf '%s\n' "$entries" | grep -q 'manifest\.txt' || {
  echo "备份包里没有 manifest.txt，不像 backup.sh 的产物，拒绝恢复" >&2; exit 1; }
printf '%s\n' "$entries" | grep -q 'manifest-files\.txt' || {
  echo "备份包里没有 manifest-files.txt 逐文件清单，无法逐文件校验，拒绝恢复（旧包请重新备份）" >&2; exit 1; }

# staging 同盘：放在 NAS_DIR 父目录下（与主要恢复目标同盘，不用
# /tmp 小 tmpfs），空间先查：解包大小（tar 条目大小合计）+10%
# 余量大于该盘可用空间就中止，不边解边填满磁盘。
staging_parent="$(dirname "$NAS_DIR")"
mkdir -p "$staging_parent"
[ -L "$staging_parent" ] && { echo "$staging_parent 是符号链接，拒绝在其下建 staging" >&2; exit 1; }
unpack_bytes="$(tar -tvzf "$archive" | awk '{s += $3} END {print s + 0}')"
avail_bytes="$(df -B1 --output=avail "$staging_parent" 2>/dev/null | tail -1 | tr -d ' ')"
if [ -n "$avail_bytes" ] && [ "$unpack_bytes" -gt 0 ]; then
  need_bytes=$((unpack_bytes + unpack_bytes / 10 + 104857600))
  if [ "$avail_bytes" -lt "$need_bytes" ]; then
    echo "恢复盘可用空间不足：可用 $avail_bytes 字节，解包约 $unpack_bytes 字节（需含余量 $need_bytes），中止恢复" >&2
    exit 1
  fi
fi
staging="$(mktemp -d "$staging_parent/.restore-staging.XXXXXX")"
chmod 700 "$staging"
trap 'rm -rf "$staging"' EXIT
tar -xzf "$archive" -C "$staging"
# 解包后再查一遍链接（条目类型检查与解包之间不留缝）。
if [ -n "$(find "$staging" -type l -print -quit)" ]; then
  echo "解包结果含符号链接，拒绝恢复" >&2
  exit 1
fi
# 逐文件 SHA256 校验：manifest-files.txt 每行必须全对，且包内
# 普通文件集合与清单集合完全一致（多出未登记文件同样拒绝）。
if ! (cd "$staging" && sha256sum -c manifest-files.txt >/dev/null); then
  echo "逐文件 SHA256 校验失败（manifest-files.txt），包已损坏或被改，拒绝恢复" >&2
  exit 1
fi
listed="$(cd "$staging" && sed -e '/^\\/{s/^\\//;s/\\\\/\\/g;}' manifest-files.txt | cut -c67- | sort)"
actual="$(cd "$staging" && find . -type f ! -name manifest-files.txt | sort)"
actual_count="$(cd "$staging" && find . -type f ! -name manifest-files.txt -print0 | tr -cd '\0' | wc -c)"
if [ "$listed" != "$actual" ]; then
  echo "包内文件与 manifest-files.txt 清单不一致（多/少文件），拒绝恢复" >&2
  diff <(printf '%s\n' "$listed") <(printf '%s\n' "$actual") >&2 || true
  exit 1
fi
echo "逐文件 SHA256 校验通过（$actual_count 个文件）"

echo "=== 备份清单 manifest ==="
cat "$staging/manifest.txt"
echo "========================="

if [ "$yes" -ne 1 ]; then
  echo "以上为预览（已逐文件校验），未写入任何目标文件。确认恢复（覆盖 $NAS_DIR、$IMMICH_LIBRARY_DIR、"
  echo "$AGENT_STATE_DIR、$DEPLOY_DIR/.env）请重跑并加 --yes；覆盖前会先做恢复前快照。"
  exit 0
fi

for d in "$NAS_DIR" "$IMMICH_LIBRARY_DIR" "$AGENT_STATE_DIR" "$DEPLOY_DIR"; do
  [ -L "$d" ] && { echo "$d 是符号链接，拒绝恢复写入，请先人工确认" >&2; exit 1; }
  # 目标树内已有符号链接时 cp -a 可能跟随写到目标外，拒绝。
  if [ -d "$d" ] && [ -n "$(find "$d" -type l -print -quit 2>/dev/null)" ]; then
    echo "$d 内含符号链接（如 $(find "$d" -type l -print -quit)），拒绝恢复写入，请先人工处理链接" >&2
    exit 1
  fi
done
[ -L "$DEPLOY_DIR/.env" ] && { echo "$DEPLOY_DIR/.env 是符号链接，拒绝恢复写入" >&2; exit 1; }
[ -L "$DEPLOY_DIR/.env.pre-restore" ] && { echo "$DEPLOY_DIR/.env.pre-restore 是符号链接，拒绝覆盖" >&2; exit 1; }

# 恢复前快照位置先定好并校验（停服务前发现问题就不停服务）：
# 不能已存在、不能是系统目录、不能与任一恢复目标互相包含
# （快照进目标会被恢复覆盖，目标进快照会递归拷贝）。
canon() { realpath -m -- "$1" 2>/dev/null || printf '%s' "$1"; }
snapshot_dir="$(canon "${PRE_RESTORE_SNAPSHOT_DIR:-$staging_parent/pre-restore-$(date '+%Y%m%d-%H%M%S')-$$}")"
case "$snapshot_dir" in
  /|/bin|/boot|/dev|/etc|/home|/lib|/lib64|/opt|/proc|/root|/run|/sbin|/srv|/sys|/usr|/var|/var/lib)
    echo "快照目录 $snapshot_dir 是系统目录，拒绝；请用 PRE_RESTORE_SNAPSHOT_DIR 指定如 /srv/pre-restore-xxx" >&2; exit 1 ;;
esac
[ -e "$snapshot_dir" ] || [ -L "$snapshot_dir" ] && {
  echo "快照目录 $snapshot_dir 已存在，拒绝复用（防混入旧快照）；换一个 PRE_RESTORE_SNAPSHOT_DIR" >&2; exit 1; }
[ -d "$(dirname "$snapshot_dir")" ] || {
  echo "快照目录的父目录 $(dirname "$snapshot_dir") 不存在，拒绝自动创建路径树" >&2; exit 1; }
for d in "$NAS_DIR" "$IMMICH_LIBRARY_DIR" "$AGENT_STATE_DIR" "$DEPLOY_DIR"; do
  d_canon="$(canon "$d")"
  case "$d_canon/" in
    "$snapshot_dir"/*) echo "恢复目标 $d 在快照目录内，会递归拷贝，拒绝" >&2; exit 1 ;;
  esac
  case "$snapshot_dir/" in
    "$d_canon"/*) echo "快照目录在恢复目标 $d 内，会被恢复覆盖，拒绝" >&2; exit 1 ;;
  esac
done
# 快照空间预检：与快照同文件系统的目标走硬链接几乎不占空间，
# 只按跨文件系统目标的实际大小估算；硬链接因权限等失败退回
# 普通拷贝时可能中途空间不足——那时快照失败中止、目标未覆盖。
snapshot_parent_dev="$(stat -c %d "$(dirname "$snapshot_dir")" 2>/dev/null || echo unknown)"
snapshot_need=0
for d in "$NAS_DIR" "$IMMICH_LIBRARY_DIR" "$AGENT_STATE_DIR"; do
  if [ -d "$d" ] && { [ "${PRE_RESTORE_SNAPSHOT_COPY:-}" = "1" ] \
      || [ "$(stat -c %d "$d" 2>/dev/null || echo other)" != "$snapshot_parent_dev" ]; }; then
    b="$(du -sb "$d" 2>/dev/null | awk '{print $1}')"; snapshot_need=$((snapshot_need + ${b:-0}))
  fi
done
avail_bytes="$(df -B1 --output=avail "$(dirname "$snapshot_dir")" 2>/dev/null | tail -1 | tr -d ' ')"
if [ -n "$avail_bytes" ] && [ "$snapshot_need" -gt 0 ] \
  && [ "$avail_bytes" -lt $((snapshot_need + snapshot_need / 10 + 104857600)) ]; then
  echo "快照盘可用空间不足：可用 $avail_bytes 字节，跨盘快照约需 $snapshot_need 字节，中止恢复（目标未覆盖）" >&2
  exit 1
fi
echo "恢复前快照将写入：$snapshot_dir"

# 恢复前停服务：覆盖 NAS/Immich/agent 文件时服务还在跑会写坏
# 数据（尤其数据库与聊天记录）。能停就停；停不掉中止，要求人工
# 停好后以 CONFIRM_SERVICES_STOPPED=1 明确确认再跑。
if [ "${CONFIRM_SERVICES_STOPPED:-}" != "1" ]; then
  if command -v docker >/dev/null 2>&1 && [ -f "$DEPLOY_DIR/docker-compose.yml" ]; then
    # ps 失败不等于没在跑：确认不了就中止，要求人工确认变量。
    if ! running="$(docker compose -f "$DEPLOY_DIR/docker-compose.yml" --profile immich ps -q 2>/dev/null)"; then
      echo "无法确认 docker compose 服务状态（docker 不可用？），中止恢复；确认服务已停后加 CONFIRM_SERVICES_STOPPED=1 重跑" >&2
      exit 1
    fi
    if [ -n "$running" ]; then
      echo "恢复前停止 docker compose 服务..."
      docker compose -f "$DEPLOY_DIR/docker-compose.yml" --profile immich stop || {
        echo "docker compose 服务停止失败，中止恢复；人工停好后加 CONFIRM_SERVICES_STOPPED=1 重跑" >&2; exit 1; }
    fi
  fi
  if command -v systemctl >/dev/null 2>&1; then
    agent_state="$(systemctl is-active family-nas-agent 2>/dev/null || true)"
    case "$agent_state" in
      active|activating|reloading|deactivating)
        echo "恢复前停止 family-nas-agent 服务..."
        systemctl stop family-nas-agent || {
          echo "family-nas-agent 停止失败，中止恢复；人工停好后加 CONFIRM_SERVICES_STOPPED=1 重跑" >&2; exit 1; } ;;
    esac
  fi
else
  echo "CONFIRM_SERVICES_STOPPED=1：按已人工停服务处理（恢复后按提示重新启动）"
fi

# ---- 恢复前快照：服务已停、目标尚未覆盖时做，失败即中止 ----
# 快照含 .env 与 agent 状态（机密）：目录 700、清单 600，恢复后
# 保留供人工回滚，核对无误再人工删除，不要放进 Samba 共享。
snapshot_fail() {
  echo "错误：恢复前快照失败（$1），中止恢复，目标尚未覆盖；不完整快照在 $snapshot_dir，可人工删除" >&2
  exit 1
}
mkdir "$snapshot_dir" || snapshot_fail "无法创建快照目录"
chmod 700 "$snapshot_dir" || snapshot_fail "无法收紧快照目录权限"
{
  echo "family-nas pre-restore snapshot"
  echo "created: $(date '+%Y-%m-%d %H:%M:%S %z')"
  echo "restoring_from: $archive"
  echo "contains_secrets: yes (deploy/.env + agent state)"
} > "$snapshot_dir/snapshot-manifest.txt" || snapshot_fail "无法写快照清单"
chmod 600 "$snapshot_dir/snapshot-manifest.txt"
snapshot_tree() { # $1=当前目标目录 $2=快照内目录名
  mkdir -p "$snapshot_dir/$2" || return 1
  if [ -d "$1" ]; then
    if [ "${PRE_RESTORE_SNAPSHOT_COPY:-}" = "1" ]; then
      mode="copy-forced"
      cp -a "$1/." "$snapshot_dir/$2/" || return 1
    else
      mode="hardlink"
      cp -al "$1/." "$snapshot_dir/$2/" 2>/dev/null || {
        mode="copy"
        cp -a "$1/." "$snapshot_dir/$2/" || return 1
      }
    fi
    src_count="$(find "$1" -type f | wc -l)"
    snap_count="$(find "$snapshot_dir/$2" -type f | wc -l)"
    [ "$src_count" -eq "$snap_count" ] || return 1
    echo "snapshot_ok: $1 -> $2 mode=$mode files=$snap_count" >> "$snapshot_dir/snapshot-manifest.txt"
    echo "已快照 $1（$mode，$snap_count 个文件）"
  else
    echo "snapshot_missing: $1 -> $2（恢复前不存在）" >> "$snapshot_dir/snapshot-manifest.txt"
    echo "快照：$1 恢复前不存在，已在清单标注"
  fi
}
snapshot_tree "$NAS_DIR" nas || snapshot_fail "NAS 目录快照"
snapshot_tree "$IMMICH_LIBRARY_DIR" immich-library || snapshot_fail "Immich 照片库快照"
snapshot_tree "$AGENT_STATE_DIR" agent-state || snapshot_fail "agent 状态快照"
if [ -f "$DEPLOY_DIR/.env" ]; then
  install -m 600 "$DEPLOY_DIR/.env" "$snapshot_dir/deploy.env" || snapshot_fail "deploy/.env 快照"
  echo "snapshot_ok: $DEPLOY_DIR/.env -> deploy.env" >> "$snapshot_dir/snapshot-manifest.txt"
else
  echo "snapshot_missing: $DEPLOY_DIR/.env（恢复前不存在）" >> "$snapshot_dir/snapshot-manifest.txt"
fi
if [ -f "$DEPLOY_DIR/immich-db-restore.sql" ]; then
  install -m 600 "$DEPLOY_DIR/immich-db-restore.sql" \
    "$snapshot_dir/immich-db-restore.sql" || snapshot_fail "现有 immich-db-restore.sql 快照"
fi
echo "snapshot_complete: yes" >> "$snapshot_dir/snapshot-manifest.txt"
echo "恢复前快照完成：$snapshot_dir"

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
    # 恢复前已停全部 compose 服务：导入时只单独起 immich-db
    # （app/samba 保持停止，防导入中途写入），等就绪再导入。
    docker compose -f "$DEPLOY_DIR/docker-compose.yml" --profile immich up -d immich-db
    db_ready=0
    for _ in $(seq 1 30); do
      if docker compose -f "$DEPLOY_DIR/docker-compose.yml" --profile immich \
           exec -T immich-db pg_isready -U postgres >/dev/null 2>&1; then
        db_ready=1; break
      fi
      sleep 2
    done
    if [ "$db_ready" -ne 1 ]; then
      echo "错误：immich-db 60 秒内未就绪，未导入数据库（文件已恢复，恢复前快照在 $snapshot_dir）" >&2
      exit 1
    fi
    # 导入前先把当前库导出进恢复前快照：导出失败/不完整就不导入，
    # 不拿现有库去赌。文件树已恢复，失败时靠快照人工回滚。
    if docker compose -f "$DEPLOY_DIR/docker-compose.yml" --profile immich \
         exec -T immich-db pg_dump -U postgres --clean --if-exists immich \
         > "$snapshot_dir/immich-db-pre-restore.sql" 2>/dev/null \
      && [ -s "$snapshot_dir/immich-db-pre-restore.sql" ] \
      && grep -q 'PostgreSQL database dump complete' \
           "$snapshot_dir/immich-db-pre-restore.sql"; then
      chmod 600 "$snapshot_dir/immich-db-pre-restore.sql"
      echo "当前数据库已导出到快照：$snapshot_dir/immich-db-pre-restore.sql"
    else
      rm -f "$snapshot_dir/immich-db-pre-restore.sql"
      echo "错误：当前数据库导出失败，未导入备份 SQL（文件已恢复，恢复前快照在 $snapshot_dir）" >&2
      exit 1
    fi
    # ON_ERROR_STOP=1：任一 SQL 报错立即停并以非零退出（set -e
    # 中止脚本），不把半导入的库报成导入完成。
    docker compose -f "$DEPLOY_DIR/docker-compose.yml" --profile immich \
      exec -T immich-db \
      psql -v ON_ERROR_STOP=1 -U postgres -d immich < "$DEPLOY_DIR/immich-db-restore.sql"
    echo "数据库导入完成"
  else
    echo "未自动导入。确认 Immich 版本与备份时一致、且要覆盖现有库后，手动执行："
    echo "  docker compose -f deploy/docker-compose.yml --profile immich exec -T immich-db psql -v ON_ERROR_STOP=1 -U postgres -d immich < deploy/immich-db-restore.sql"
  fi
else
  echo "警告：包内没有 Immich 数据库 SQL（备份时未导出），Immich 只能恢复照片文件" >&2
fi

echo "恢复完成。恢复前快照保留在：$snapshot_dir（含机密，核对恢复无误后人工删除）"
echo "下一步："
echo "  1) sh deploy/check-env.sh"
echo "  2) sudo bash deploy/up.sh（带 Immich 加 --profile immich up -d）"
echo "  3) systemctl restart family-nas-agent && bash deploy/health-check.sh"
