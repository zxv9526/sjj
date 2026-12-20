# Windows → Debian 无人值守刷机模块设计方案

> 本文件记录 Debian 安装接口、前置安全校验、无人值守引导和故障救援方案。
> 现状（2026-12-20）：接口与 staged 骨架已实现，ESP/BCD 引导写入与重启
> 未实现、未经真机验证，Debian 安装闭环未打通；文中涉及引导写入的步骤
> 均为待启用设计，不要当已打通。组网令牌按用户决定先保留构建注入写死。

## 1. 适用前提与红线（任一不满足直接拒绝执行）

在进入下载或写引导前，由服务端强制读取 `agent/detect.go` 的 `parseDetectReport` 结构化结果进行硬校验（**非全部满足直接返回 `ok: false` 与失败原因**）：

1. `IsAdmin == true`：必须是 Windows 管理员权限（否则无法读固件/改 ESP/改 BCD）。
2. `UEFI == "UEFI"`：第一阶段仅支持 UEFI GPT 主机，Legacy BIOS/MBR 暂不自动引导，提示改用 U 盘安装。
3. `SecureBoot == false`：必须已关闭 Secure Boot（否则未签名的 Debian netboot / GRUB 引导器无法启动；若开启需由客服弹窗引导客户进 BIOS 关闭）。
4. `BitLocker` 非激活状态：C 盘或系统盘不能处于已加密/保护开启状态（防止访问或重建引导受阻；开启时提示先暂停或关闭设备加密）。
5. `HasWiredEthernet == true`：Debian netboot 无人值守安装阶段依赖有线网卡 DHCP 联网拉包并执行首次回连，纯 Wi-Fi 设备拒绝自动无人值守，改为写离线 ISO 或 U 盘方案。
6. `SystemDriveFreeGB >= 4.0`：至少保留 4GB 剩余空间用于存放安装镜像/临时内核文件。
7. 客服确认：**必须**先不带确认调用安装接口拿到服务端生成的
   结构化 `required_plan`（文案由实测磁盘身份与参数生成，客服
   自由文案不能替代），原样以 `{danger: true, plan: required_plan}`
   推送弹窗（note 只能作补充说明），客户确认后从 instruct status
   取 `instruct_id`/`plan_id`/`ack_nonce` 回传执行。TTL（NAS 版）：
   推送后 30 分钟内须确认、确认后 5 分钟内须消费，确认一次一用；
   `dry_run` 与正式共用同一 plan 且**只校验不消费确认**，同一
   确认可在确认后 5 分钟内接着用于正式 staged，不用重新推送；
   过期或任一绑定参数（目标盘身份/镜像/agent_url/carry_over 等）
   变化才重新推送。格式见 `handleDebianInstall`。
   - 文案明确告知：**“即将清空整块目标磁盘并安装 Debian 服务器系统，原有 Windows 与个人文件将全部删除且无法恢复。”**
   - 客户必须勾选“我已知晓风险并已做好备份”并等待 5 秒倒计时结束才能点击确认。

## 2. 接口规划（`agent/` 新增 `install_debian.go`）

所有接口均走 `X-Agent-Token` 鉴权，写操作均经过 `guardRemote()` 与 `beginRemoteOp()`：

1. `GET /install/debian/check`
   - 实时运行一次 `detect`，结合上述前置条件返回（含已连接有线网卡型号列表 `wired_nics` 与磁盘清单 `disks`）：
     ```json
     {
       "ready": false,
       "checks": {
         "windows_host": true,
         "is_admin": true,
         "uefi": true,
         "secure_boot_off": false,
         "bitlocker_off": true,
         "wired_ethernet": true,
         "free_space_ok": true
       },
       "wired_nics": ["Ethernet | Realtek PCIe GbE Family Controller | 1 Gbps"],
       "disks": [{"number": "0", "partition_style": "GPT", "bus_type": "NVMe", "is_boot": true, "size": "512GB"}],
       "blocking_reasons": ["SecureBoot 未关闭或状态未知，请先引导客户在 BIOS 中关闭 Secure Boot"],
       "detected": { ... }
     }
     ```
2. `POST /install/debian`
   - 请求体（`mirror_host` 默认 `mirrors.tuna.tsinghua.edu.cn`；若省略 `kernel_url` / `initrd_url`，会自动拼接对应镜像站 Bookworm amd64 netboot 默认地址，但仍**必须**提供从镜像站 `.../images/SHA256SUMS` 核对后的 64 位 `kernel_sha256` / `initrd_sha256`）：
     ```json
     {
       "mirror_host": "mirrors.tuna.tsinghua.edu.cn",
       "kernel_url": "https://mirrors.tuna.tsinghua.edu.cn/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/linux",
       "kernel_sha256": "<来自同镜像站 images/SHA256SUMS 的 64 位哈希>",
       "initrd_url": "https://mirrors.tuna.tsinghua.edu.cn/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/initrd.gz",
       "initrd_sha256": "<来自同镜像站 images/SHA256SUMS 的 64 位哈希>",
       "target_disk": "/dev/nvme0n1",
       "instruct_id": 3,
       "dry_run": false,
       "agent_url": "https://example.com/releases/family-nas-agent-linux",
       "agent_sha256": "<Linux agent 二进制的 64 位哈希>",
       "carry_over_config": true
     }
     ```
     - `agent_url` / `agent_sha256`：刷好 Debian 后首次开机下载的 Linux agent 二进制地址与校验哈希。`agent_url` 非空时必须是 http/https（不接受内嵌账号密码的 URL）且 `agent_sha256` 必须为 64 位 hex，否则 400；`agent_url` 为空表示开机后手动装 agent（firstboot 只预置配置与 marker 并写日志说明），此时不接受单独传 `agent_sha256`。
     - `carry_over_config`：默认 `true`。把当前 hostname、配对 token 与 `tailscale.json`（已保存的 `auth_key`/`control_url`/`remote_assist`；组网令牌按用户决定先保留构建注入写死，`tailscale.json` 可能为空、靠同批 Linux agent 内嵌机密入网）预置进新系统状态目录，Debian 开机后 agent 以同一 hostname、同一配对令牌回连。传 `false` 时不把任何机密写进 preseed，新系统需重新配置组网并生成新配对码。
     - `dry_run: true` 响应含 `agent_url`、`carry_over`/`carry_over_config` 与 `carry_over_has_auth_key`（只回显是否带了机密）；`preseed_preview` 中密码、token、auth key 明文与 late_command 的长 base64 块（内含机密编码）一律打码，响应不回显 auth key/token 明文。
   - 执行步骤：
     1. 再次运行前置安全校验；不满足直接拒绝并更新状态。
     2. 校验结构化 plan 确认：`instruct_id`/`plan_id`/`ack_nonce` 与本次参数重算的 plan 一致、已确认且在确认后 5 分钟窗口内；dry_run 只 peek 不消费，正式才一次性消费。仅 `acked == true` 不够。
     3. 按 `detect` 的 `DiskStyle` 总线类型（`NVMe` -> `/dev/nvme0n1`，`SATA/ATA` -> `/dev/sda`；多盘或 `USB` 盘必须由客服显式传入 `target_disk` 并校验证匹配，防装错盘）。
     4. 生成 `preseed.cfg`（锁定语言/地区避免交互卡住、启用 `hw-detect/load_firmware` 与 `apt-setup/non-free-firmware`、创建随机强密码 `nas` 用户并禁用 root 密码登录、清理旧 LVM/MD 后按 `target_disk` 整盘分区、预装 `openssh-server sudo curl ca-certificates`）。`late_command` 除开 ssh、建 `/srv/*` 目录外，还把 firstboot 脚本与 systemd oneshot 单元以 base64 嵌入、在目标系统内解码落盘（见第 3 节回连流程）；preseed 文件权限 0600，机密只进该文件与目标系统状态目录，不进日志/响应。
     5. 下载内核/initrd 到工作目录并严格校验 SHA256（缺哈希拒绝），实时同步进度到 `/install/debian/status` 与客户界面，支持客户“暂停远程控制”立即中断。
     6. `dry_run: true` 时仅生成预览并返回（不写 preseed、不下载、不写盘、不消费确认、不回明文密码）；正式模式当前停在 `staged` 暂存校验完成状态，staged preseed 含机密、2 小时过期自动清理，待 Windows 测试机实测后再启用 cpio 追加、ESP 写入与一次性 BCD/重启。
3. `GET /install/debian/status`（只读，客户暂停远程控制时也可查）
   - 返回当前阶段（`idle` / `checking` / `blocked` / `dry_run_ok` /
     `downloading` / `staged` / `cancelled` / `error`）及摘要，并同步到
     `/uistatus` 让客户页面实时可见。`staged` 是当前实现的终点，
     不代表已刷入 Debian。

## 3. Debian 侧 agent 回连流程（配置延续）

1. **preseed 落盘**：`late_command` 在目标系统写入 `/usr/local/sbin/family-nas-firstboot.sh`（0700，root；carry-over 时内含 hostname/token/`tailscale.json` 的 base64 编码）与 `/etc/systemd/system/family-nas-firstboot.service`（oneshot，`WantedBy=multi-user.target`，已 `systemctl enable`），并建 `/var/lib/family-nas-agent`（0700）。脚本与单元以 base64 嵌入 preseed、在目标系统内用 coreutils `base64 -d` 解码，避免 preseed 里的 shell 转义；整行数 KB。
2. **首次开机**：firstboot 先把 carry-over 的 `hostname`/`token`/`tailscale.json` 写进 `/var/lib/family-nas-agent/`（0600），再按 `agent_url` 用 curl 下载 agent 到 `/usr/local/bin/family-nas-agent` 并校验 `agent_sha256`（已装且哈希一致则跳过下载），写 `/etc/systemd/system/family-nas-agent.service`（`StateDirectory=family-nas-agent`、`StateDirectoryMode=0700`、`ExecStart` 带 `-state /var/lib/family-nas-agent` 且**不带 `-hostname`**，以便读持久 hostname 文件、`Restart=always`），`daemon-reload` 后 enable；已入网则不重启，未入网才 restart 并轮询本机 `18080/healthz`（无机密，只回 ok/connected/尾网 IP）确认 `connected:true`，健康验证通过才写 done 并自删含机密编码的 firstboot 脚本。
3. **回连**：agent 读状态目录的 `tailscale.json` 用保存的 auth key/control 入网（构建注入版 tailscale.json 可能为空，此时靠下载的 Linux agent 内嵌机密入网，前提是 agent_url 指向同批构建产物），读 `hostname` 文件以刷机前同一 hostname 出现，读 `token` 文件配对令牌不变，客服无需重新配对。前提：保存的机密须为 **Reusable**（tsnet 节点状态不延续，Debian 侧是新节点注册；一次性 key 会导致回连失败，需重新下发）；Tailscale 后台若留有旧同名设备，新设备名可能被加后缀，删旧设备即可。carry-over 只延续已保存到 `tailscale.json` 的配置，经环境变量/激活文件注入而未保存的 auth key 不会带过去；构建注入版同理（`carry_over_has_auth_key=false` 时注意，此时回连依赖 agent_url 产物内嵌的机密）。
4. **幂等与重试**：脚本可重复执行；健康验证通过后才写 `/var/lib/family-nas-agent/.firstboot-done` 并自删脚本，之后开机直接退出、不再下载（单元另有 `ConditionPathExists` 跳过，`TimeoutStartSec=900` 覆盖最长 600 秒下载+180 秒健康等待）。下载/校验/健康验证失败时脚本非零退出且**不写 done**，oneshot 单元 `Restart=on-failure`（30 秒）重试，下次开机也会再试；配置在下载前已落盘，失败不丢身份。
5. **无 `agent_url`**：已装二进制存在则沿用并继续写服务+健康验证；无已装二进制时写 carry-over 配置与 `.firstboot-manual-agent` marker 后**非零退出、不写 done**（不假完成），靠单元重试/下次开机再试，人工按 `deploy/family-nas-firstboot.sh` 补装后重跑即可闭环。
6. **机密边界**：auth key/token 只出现在 preseed 文件（0600）、目标系统 firstboot 脚本（0700）与状态目录文件（0600）中；日志只记动作不记机密与完整下载 URL，接口响应与 `preseed_preview` 打码（见第 2 节）。
7. **deploy/ 独立版与健康检查**：`deploy/family-nas-firstboot.sh` + `deploy/family-nas-firstboot.service` 是嵌入脚本的独立版（手动/救援补装：`AGENT_URL` 或 `AGENT_BIN_SRC` + `AGENT_SHA256`，`CARRY_DIR`/`PAIRING_TOKEN_FILE` 恢复身份 0600）。两版现已同口径：启动后轮询本机 `18080/healthz` 确认 `connected:true` 才写 `.firstboot-done`，超时非零退出重试；嵌入版单元 `TimeoutStartSec=900`。独立版健康检查另查 systemd active 与本地聊天口 `/health`，且无二进制来源时同样非零退出不写 done。`deploy/health-check.sh` 做本机健康检查（不打印令牌）。代码已对齐不等于真机验证：引导写入未闭环前不要宣称首启已验证入网。agent 无主动心跳，客服侧靠后端/operator 轮询尾网 8765 `/health`。
8. **`agent_url` 托管约束**：Linux agent 内嵌组网机密，GitHub Actions artifact 需登录且 30 天过期、不能直链；`agent_url` 必须是同批 `family-nas-agent-linux` 的短时签名 URL（SHA 取同批 `SHA256SUMS.txt`），禁止公开长期托管。签名过期是首启失败的预期故障模式之一，靠第 7 条手动补装兜底。
9. **NAS 服务未自动部署**：preseed 只建 `/srv/*` 目录，不装 Docker/Samba/Immich；Debian 回连后由客服按 `deploy/` 手动部署（compose 清单已备：Samba 默认、Immich 为可选 profile，`up.sh` + check-env 门禁，端口默认绑 127.0.0.1、局域网访问设 `BIND_ADDR`；但不是一键部署、未经真机验证，备份/恢复见 `docs/BACKUP_RESTORE.md`），刷机闭环与 NAS 闭环是两段，不要混为一谈。

## 4. 失败恢复与 U 盘救援方案

- **情况 A：下载/校验/准备引导阶段失败**：尚未改动 ESP 或未触发重启，Windows 原系统完全无损，清理临时文件后即可重试。
- **情况 B：重启后未进入 Debian 安装器（回退或卡在引导菜单）**：
  - 由于保留了原有 `\EFI\Microsoft\Boot\bootmgfw.efi`，按主机启动热键（常见 F12 / F11 / F8 / ESC）选 Windows Boot Manager 即可回到原 Windows。
- **情况 C：安装中途断电或盘已清空但未联网回连**：
  - 需要客户使用准备好的 **Debian Netinst / Live U 盘** 启动救援（客服提前在发货/下单须知中告知客户需自备显示器/电视或 U 盘之一）：
    1. 用另一台电脑使用 Rufus / Ventoy 写入官方 Debian ISO；
    2. 插上小主机并按开机快捷键从 U 盘引导完成基础安装；
    3. 按 `deploy/family-nas-agent.service` 恢复 `family-nas-agent-linux` 回连，或人工远程完成余下配置。

## 5. 验收前约定

- 在没有真实 Windows 小主机测试环境前，可先实现 `/install/debian/check` 与 `dry_run: true` 逻辑；涉及 `mountvol /S`、`bcdedit` 写入和 `shutdown /r` 的实机切换步骤，必须在测试小主机实测通过后才对外启用。
