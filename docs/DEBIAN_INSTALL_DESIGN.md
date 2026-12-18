# Windows → Debian 无人值守刷机模块设计方案

> 本文件响应 `MUSE_REVIEW.txt` P0.2，在写入磁盘/BCD 改动代码前先确定接口、前置安全校验、无人值守引导和故障救援方案。

## 1. 适用前提与红线（任一不满足直接拒绝执行）

在进入下载或写引导前，由服务端强制读取 `agent/detect.go` 的 `parseDetectReport` 结构化结果进行硬校验（**非全部满足直接返回 `ok: false` 与失败原因**）：

1. `IsAdmin == true`：必须是 Windows 管理员权限（否则无法读固件/改 ESP/改 BCD）。
2. `UEFI == "UEFI"`：第一阶段仅支持 UEFI GPT 主机，Legacy BIOS/MBR 暂不自动引导，提示改用 U 盘安装。
3. `SecureBoot == false`：必须已关闭 Secure Boot（否则未签名的 Debian netboot / GRUB 引导器无法启动；若开启需由客服弹窗引导客户进 BIOS 关闭）。
4. `BitLocker` 非激活状态：C 盘或系统盘不能处于已加密/保护开启状态（防止访问或重建引导受阻；开启时提示先暂停或关闭设备加密）。
5. `HasWiredEthernet == true`：Debian netboot 无人值守安装阶段依赖有线网卡 DHCP 联网拉包并执行首次回连，纯 Wi-Fi 设备拒绝自动无人值守，改为写离线 ISO 或 U 盘方案。
6. `SystemDriveFreeGB >= 4.0`：至少保留 4GB 剩余空间用于存放安装镜像/临时内核文件。
7. 客服确认：**必须**先推送 `danger: true` 弹窗并等待 `/phone/instruct/status` 返回 `acked == true`：
   - 文案明确告知：**“即将清空整块目标磁盘并安装 Debian 服务器系统，原有 Windows 与个人文件将全部删除且无法恢复。”**
   - 客户必须勾选“我已知晓风险并已做好备份”并等待 5 秒倒计时结束才能点击确认。

## 2. 接口规划（`agent/` 新增 `install_debian.go`）

所有接口均走 `X-Agent-Token` 鉴权，写操作均经过 `guardRemote()` 与 `beginRemoteOp()`：

1. `GET /install/debian/check`
   - 实时运行一次 `detect`，结合上述 7 项前置条件返回：
     ```json
     {
       "ready": false,
       "checks": {
         "is_admin": true,
         "uefi": true,
         "secure_boot_off": false,
         "bitlocker_off": true,
         "wired_ethernet": true,
         "free_space_ok": true
       },
       "blocking_reasons": ["SecureBoot 已开启，请先引导客户在 BIOS 关闭"],
       "detected": { ... }
     }
     ```
2. `POST /install/debian`
   - 请求体：
     ```json
     {
       "kernel_url": "https://mirrors.tuna.tsinghua.edu.cn/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/linux",
       "kernel_sha256": "...",
       "initrd_url": "https://mirrors.tuna.tsinghua.edu.cn/debian/dists/bookworm/main/installer-amd64/current/images/netboot/debian-installer/amd64/initrd.gz",
       "initrd_sha256": "...",
       "grub_url": "...",
       "grub_sha256": "...",
       "mirror_host": "mirrors.tuna.tsinghua.edu.cn",
       "target_disk_hint": "nvme0n1",
       "instruct_id": 3,
       "dry_run": false
     }
     ```
   - 执行步骤：
     1. 再次运行前置安全校验；不满足直接拒绝。
     2. 校验 `instruct_id` 对应的 `danger: true` 弹窗已由客户确认（`acked == true`）。
     3. 复用 `download.go` 或独立带进度校验器下载内核/initrd 到工作目录并严格校验 SHA256（缺哈希拒绝）。
     4. 生成 `preseed.cfg`（配置国内镜像源 `mirrors.tuna.tsinghua.edu.cn` / `mirrors.ustc.edu.cn`、禁用交互、整盘分区、安装 `openssh-server` + `curl` + `ca-certificates`，并在 `preseed/late_command` 自动安装 `family-nas-agent-linux` 与 `deploy/family-nas-agent.service` 实现重启后自动回连客服）。
     5. 把 `preseed.cfg` 打包为 cpio 追加到 `initrd.gz` 末尾（Debian 官方支持多段 gzip cpio initrd 自动拼接，无需重解包）。
     6. 挂载临时 ESP 分区盘符（如 `mountvol Z: /S`），把 `linux`、`initrd.gz`、带 `grub.cfg` 的独立 UEFI 引导文件写入 `\EFI\familynas\`，并用 `bcdedit /copy {bootmgr}` + `/set` 配置一次性下次启动项（不覆盖 Windows 主引导，失败时重启仍可回 Windows）。
     7. `dry_run: true` 时到第 6 步写盘前停止并返回预演结果；正式模式写入引导后延迟 5 秒执行 `shutdown /r /t 5`。
3. `GET /install/debian/status`
   - 返回当前刷机阶段（`idle` / `checking` / `downloading` / `preparing_esp` / `awaiting_confirm` / `rebooting` / `error`）及详细日志摘要，并同步到 `/uistatus` 让客户页面实时可见。

## 3. 失败恢复与 U 盘救援方案

- **情况 A：下载/校验/准备引导阶段失败**：尚未改动 ESP 或未触发重启，Windows 原系统完全无损，清理临时文件后即可重试。
- **情况 B：重启后未进入 Debian 安装器（回退或卡在引导菜单）**：
  - 由于保留了原有 `\EFI\Microsoft\Boot\bootmgfw.efi`，按主机启动热键（常见 F12 / F11 / F8 / ESC）选 Windows Boot Manager 即可回到原 Windows。
- **情况 C：安装中途断电或盘已清空但未联网回连**：
  - 需要客户使用准备好的 **Debian Netinst / Live U 盘** 启动救援（客服提前在发货/下单须知中告知客户需自备显示器/电视或 U 盘之一）：
    1. 用另一台电脑使用 Rufus / Ventoy 写入官方 Debian ISO；
    2. 插上小主机并按开机快捷键从 U 盘引导完成基础安装；
    3. 按 `deploy/family-nas-agent.service` 恢复 `family-nas-agent-linux` 回连，或人工远程完成余下配置。

## 4. 验收前约定

- 在没有真实 Windows 小主机测试环境前，可先实现 `/install/debian/check` 与 `dry_run: true` 逻辑；涉及 `mountvol /S`、`bcdedit` 写入和 `shutdown /r` 的实机切换步骤，必须在测试小主机实测通过后才对外启用。
