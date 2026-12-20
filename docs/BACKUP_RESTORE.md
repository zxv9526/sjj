# NAS 备份与恢复说明

> 现状如实说明：备份/恢复脚本已写好并做过本地临时目录往返测试，
> **尚未在真机小主机上演练**（Debian 引导写入未闭环、无真机验收）。
> 正式交付前必须在真机上完整演练一次备份→恢复→健康检查。

## 备份什么

`deploy/backup.sh` 打包以下内容到 `/srv/backup/family-nas-backup-<时间>.tar.gz`
（另附 `.sha256` 校验文件）：

| 内容 | 来源 | 说明 |
|---|---|---|
| Samba 共享文件 | `/srv/nas` | 家人存的文件 |
| Immich 照片库 | `/srv/immich/library` | 原图/缩略图 |
| Immich 数据库 | `pg_dump` 导出 SQL | 导出失败默认中止整个备份、不生成包；不打包运行中的 postgres 数据目录 |
| agent 身份状态 | `/var/lib/family-nas-agent` | hostname、配对令牌、组网配置、聊天记录 |
| 部署密码 | `deploy/.env` | Samba/Immich 密码、BIND_ADDR 等 |

**备份包含明文密码与配对令牌，等同机密文件。** 包权限 600、目录 700；
不要放进 Samba 共享、不要上传公开网盘。拷到 U 盘/移动硬盘离线保存前建议
先加密（如 `age`/`gpg`，本项目未内置加密，属手动步骤）。只把备份留在
小主机同一块盘上不算备份——盘坏了备份一起没，至少一份离线副本。

## 怎么备份

```bash
sudo bash deploy/backup.sh              # 默认写 /srv/backup
sudo bash deploy/backup.sh /mnt/usb     # 或指定目录（如 U 盘挂载点）
# 确实没装 Immich 时才显式跳过数据库（包会标注不含 Immich 数据库）：
SKIP_DB_DUMP=1 sudo -E bash deploy/backup.sh
```

- **数据库导出失败默认中止**（容器没跑、docker 不可用、SQL 不完整
  都算）：不生成备份包、不报成功。没装 Immich 的机器必须显式
  `SKIP_DB_DUMP=1`，产出的包在 manifest 与输出里都标注不含
  Immich 数据库，不能当完整 Immich 备份。
- **一致性**：脚本默认先停写者服务（Samba、Immich server；
  Immich 数据库保持运行供导出），再导出数据库、后拷文件树，
  结束或失败都尝试把原来在跑的写者拉起；拉起失败时不报
  “备份完成”。agent 聊天状态不自动停（远程经 exec 跑备份时
  停 agent 会杀掉备份本身），属热拷贝，备份期间的新聊天消息
  可能不在包内，manifest 如实标注。实在不能停写者时显式
  `ALLOW_HOT_BACKUP=1`，文件与数据库可能差几分钟的新增/删除，
  manifest 标注 hot，恢复后人工核对。仍建议在家人不用
  NAS/Immich/聊天的时段跑。
- 同一备份目录同时只能跑一份（并发锁，拿不到锁直接退出）；归档名带
  PID 且不覆盖同秒已有备份。备份目录不能是系统目录、也不能在备份源
  内/包含备份源（防递归与机密包进共享），脚本会直接拒绝。
- 源里含符号链接会中止备份（恢复拒绝 symlink 条目，不生成恢复不了
  的包）；硬链接文件逐个存实内容。
- 大容量照片库备份需要临时空间（同盘走硬链接省空间，跨盘普通拷贝）。
- 脚本不自动删旧备份；定期手动清理 `/srv/backup` 并把最新一份拷离线。
- 建议频率：重要照片每周至少一次；改配置/升级 Immich 前先备份。

## 怎么恢复

```bash
# 1) 只看清单，不写任何文件（先确认包的时间/来源对不对）
sudo bash deploy/restore.sh /srv/backup/family-nas-backup-20261220-120000.tar.gz
# 2) 确认后真正恢复（覆盖现有 /srv/nas、照片库、agent 状态、deploy/.env）
sudo bash deploy/restore.sh --yes /srv/backup/family-nas-backup-20261220-120000.tar.gz
# 3) 按脚本输出的下一步：check-env → up.sh → 重启 agent → health-check
```

- 有 `.sha256` 校验文件时脚本先验整包哈希，不符直接拒绝；没有校验
  文件会警告。随后解包到与 NAS 同盘的 staging 并按
  `manifest-files.txt` **逐文件校验 SHA256**，文件集合与清单多/少
  都拒绝；预览模式同样先逐文件校验再展示清单（不写目标文件）。
- 包内含绝对路径/`../`/重复条目、symlink/hardlink/特殊文件条目，
  或没有 manifest/manifest-files 时拒绝恢复。只恢复自己机器的包。
  目标目录树内已有符号链接也拒绝写入，防跟随写到目标外。
- 恢复前脚本先停服务（docker compose + family-nas-agent），停不掉
  或确认不了状态就中止；人工停好后加 `CONFIRM_SERVICES_STOPPED=1`
  重跑。恢复后服务保持停止，按脚本输出的下一步重新启动。
- **覆盖前先做恢复前快照**：停服务后、覆盖任何目标前，当前
  `/srv/nas`、照片库、agent 状态、`deploy/.env`（及现有
  `immich-db-restore.sql`）先快照到 NAS 目录父目录下的
  `pre-restore-<时间>-<PID>/`（目录 700，含机密；同盘硬链接
  优先省空间，`PRE_RESTORE_SNAPSHOT_DIR` 可指定位置、须为
  不存在的新目录）。快照失败就中止、目标原样不动。快照恢复后
  保留，核对无误再人工删除，不要放进 Samba 共享。
  硬链接快照的边界：被恢复覆盖的文件快照内容不变，但恢复包里
  没有的现存文件与快照共享 inode，恢复后原地修改会连带改
  快照；要冻结的完整快照加 `PRE_RESTORE_SNAPSHOT_COPY=1`
  强制普通拷贝（占一份完整空间）。
  快照是人工回滚素材、不是自动回滚：回滚需停服务后把快照里
  `nas/`、`immich-library/`、`agent-state/`、`deploy.env`
  拷回原位，恢复新增而快照里没有的文件需人工清理。
- 现有 `deploy/.env` 还会另存为 `.env.pre-restore` 再覆盖。
- Immich 数据库 SQL 默认只落盘到 `deploy/immich-db-restore.sql`、**不自动
  导入**（导入覆盖现有库且对 Immich 版本敏感）。确认版本与备份时一致后：
  先 `sudo bash deploy/up.sh --profile immich up -d` 起服务，再按脚本打印的
  `psql -v ON_ERROR_STOP=1` 命令导入（任一 SQL 报错即停，不半导入）；
  或恢复时加 `RESTORE_DB=1`，脚本会在停全部服务后只单独起
  immich-db、等就绪、**先把当前库 pg_dump 进恢复前快照
  （`immich-db-pre-restore.sql`，导出失败就不导入）**，再以
  ON_ERROR_STOP=1 导入。备份侧 pg_dump 带
  `--clean --if-exists`，导入先删旧对象再建。
- agent 状态恢复后配对令牌/hostname 与备份时一致，客服不用重新配对；
  若备份后换过令牌，恢复会把旧令牌带回来，注意同步客服侧登记。

## 演练清单（真机验收时逐项过）

1. 备份后断开/移走离线副本，确认包与 `.sha256` 都在。
2. 在测试目录或备用机上 `restore.sh` 预览清单正确。
3. `--yes` 恢复后：Samba 能打开文件、Immich 照片与相册在、APK 聊天记录在、
   `bash deploy/health-check.sh` 退出码 0。
4. 记录演练日期与结果；没演练过的备份不要对客户承诺可恢复。
