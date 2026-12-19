# 客服备用操作手册（Muse 额度用完 / 换其他 AI 时）

## 先说清边界

exe 不是只能 Muse 连。它在客户组网里开了一个标准 HTTP 接口（端口 8765，
请求头带配对令牌 `X-Agent-Token`）。谁能进客户的组网、谁有配对令牌，
谁就能操作。所以备用方案成立，但有两个前提，缺一不可：

1. **操作者要在客服组网内**：exe/APK 构建时已注入带 tag:customer 的
   组网机密，客户双击自动入网，客户无需注册/填写任何机密，也不要让客户
   共享节点或生成 key（会破坏 ACL 隔离）。ACL 只允许管理员/operator
   连客户机 8765，客户之间互连不上。控制后端已部署在客服开发服务器，
   优先经后端操作；operator.py 直连为备用。
2. **操作者要有终端**：你自己用电脑、或能跑命令的 AI 都行；
   只能聊天的 AI（没有终端/不能装 Tailscale）仍然连不上，
   它最多照着本手册一步步指挥你敲命令。

配对令牌就是客户 exe 界面显示的 pairing token，别发公开渠道，
用完让客户在界面暂停远程控制，或退出 exe。

## 工具

`tools/operator.py`，Python 3 无第三方依赖。令牌不要写进命令行
（会进 shell 历史），先放环境变量，或不给令牌、按提示隐藏输入：

```bash
export AGENT_TOKEN=配对令牌   # Windows PowerShell: $env:AGENT_TOKEN="配对令牌"
python operator.py --host 客户组网地址100.x health
python operator.py --host 客户组网地址100.x detect
python operator.py --host 客户组网地址100.x debian-check
```

- `health` 只探活、不验令牌；令牌对不对看 `detect` 等命令，401 = 令牌不对。
- 客户暂停远程控制时，`detect`/`debian-check`/`exec`/`popup`/`phone-*`
  返回 `remote control paused by customer`（工具退出码 1），请客户在
  界面点“恢复远程控制”，不要绕过；`health`/`debian-status`/
  `popup-status` 暂停时仍可查。暂停不会导致连不上。
- 连不上先查三件事：Tailscale 连上客户组网没有、客户 exe 还开着没有、
  地址是不是组网的 100.x（不是局域网 IP）。404 多半是连错 exe 类型
  （NAS 版没有 `phone-*`，刷机版没有 `detect`/`debian-*`）。

## NAS 小主机流程

1. `health` 探活，`detect` 看硬件（管理员/UEFI/BitLocker/有线/空间）。
2. `debian-check` 前置检查。`ready=false` 就按 `blocking_reasons`
   让客户处理（关 BitLocker、插网线、关 SecureBoot 等），不要绕过。
3. 弹窗指导客户：`popup "标题" "内容"`，`popup-status` 查确认。
4. Debian 安装是危险操作：必须先 dry_run，再推 danger 弹窗
   （binding 必须与安装参数一致，确认一次一用、会过期，
   dry_run 也消费确认，正式安装前重新推送）。
   参数和 binding 格式见 `agent/install_debian.go` 的
   `handleDebianInstall`。**当前版本引导写入（ESP/BCD）和重启未实现，
   只到 staged，不能跟客户说已刷完。**
5. `exec "命令"` 是高权限后门，只在确有必要时用，
   客户界面会留操作记录，暂停远程控制后拒绝执行。

## 手机刷 root 流程

1. 客户双击 phone-root exe、手机开 USB 调试插线。
2. `phone-status` 看 adb/fastboot 设备（多台设备必须只留一台）。
3. `phone-detect` 看型号/版本/解锁状态。不可解锁机型直接停，
   售前确认；小米解锁约 7 天且清数据，先备份。
4. 刷入前必须有与手机完全同版本官方固件提取的原版
   boot/init_boot/vbmeta 备份并校验（`phone-backup-verify --device 代号 --serial 序列号`），
   版本不一致停手，不要强刷。Magisk 安装/patch/刷入自动化
   **尚未实现**，现阶段靠 `exec` 手动跑 adb/fastboot 命令，
   命令逐条确认型号和槽位，错镜像会变砖。

## 给其他 AI 的交接话术

把本手册和 `tools/operator.py` 发给它，并说明：
「客户 exe 在 Tailscale 组网里提供 HTTP 接口 8765，
令牌头 X-Agent-Token。先装 Tailscale 加入客户组网，
再用 operator.py 按手册流程操作；危险操作走 danger 弹窗确认；
Debian 引导写入和 Magisk 自动化未实现，不要假装已完成。」
