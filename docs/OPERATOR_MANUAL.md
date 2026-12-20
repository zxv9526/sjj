# 客服备用操作手册（Muse 额度用完 / 换其他 AI 时）

## 先说清边界

exe 不是只能 Muse 连。它在客户组网里开了一个标准 HTTP 接口（端口 8765，
请求头带配对令牌 `X-Agent-Token`）。谁能进客户的组网、谁有配对令牌，
谁就能操作。所以备用方案成立，但有两个前提，缺一不可：

1. **操作者要在客服组网内**：组网令牌按用户决定先保留构建注入写死，
   exe/APK 构建时已注入带 tag:customer 的组网机密，客户双击自动入网，客户无需注册/填写任何机密，也不要让客户
   共享节点或生成 key（会破坏 ACL 隔离）。ACL 只允许管理员/operator
   连客户机 8765，客户之间互连不上。控制后端已部署在客服开发服务器，
   优先经后端操作；operator.py 直连为备用。
2. **操作者要有终端**：你自己用电脑、或能跑命令的 AI 都行；
   只能聊天的 AI（没有终端/不能装 Tailscale）仍然连不上，
   它最多照着本手册一步步指挥你敲命令。

配对令牌就是客户 exe 界面显示的 pairing token，别发公开渠道，
用完让客户在界面暂停远程控制，或退出 exe。

关于 `exec` 先说清：它是带配对令牌鉴权、客户可暂停、命令哈希
审计的任意命令执行入口，另有一层黑名单式守卫拦截已知破坏性/
刷机类命令模式。**黑名单不是沙箱、不保证穷尽所有绕过写法**
（代码注释即如此定位），不能把“会被拦截”当安全承诺，更不能
靠它绕过结构化流程（Debian 安装、双系统切换、手机刷机）或
试探绕过。能走结构化接口的不要走 exec；exec 只做只读排查与
确有必要的部署动作，命令先想清楚再发。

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
- 客户暂停远程控制时请客户在界面点“恢复远程控制”，不要绕过，
  暂停不会导致连不上，但口径分 exe 类型：
  - **NAS 版**：`detect`/`debian-check`/`exec`/`popup` 返回
    `remote control paused by customer`（工具退出码 1）；
    `health`/`debian-status` 只读状态暂停时仍可查。
  - **phone-root 刷机版**：暂停即撤销全部远程授权，**含只读状态
    一律拒绝**——`health`/`phone-status`/`phone-detect`/
    `phone-backup-verify`/`phone-flash-journal`/`popup-status`/
    `exec` 全部返回 `remote control paused by customer`，
    已确认未消费的 danger 弹窗同时作废，恢复后须重新推送确认。
    暂停期间查不到状态是预期行为，不要当离线/连错 exe 处理。
- 连不上先查三件事：Tailscale 连上客户组网没有、客户 exe 还开着没有、
  地址是不是组网的 100.x（不是局域网 IP）。404 多半是连错 exe 类型
  （NAS 版没有 `phone-*`，刷机版没有 `detect`/`debian-*`）。

## NAS 小主机流程

1. `health` 探活，`detect` 看硬件（管理员/UEFI/BitLocker/有线/空间）。
2. `debian-check` 前置检查。`ready=false` 就按 `blocking_reasons`
   让客户处理（关 BitLocker、插网线、关 SecureBoot 等），不要绕过。
3. 弹窗指导客户：`popup "标题" "内容"`，`popup-status` 查确认。
4. Debian 安装是危险操作：先不带确认调一次拿到服务端生成的
   结构化 `required_plan`，原样以 `{danger:true, plan:required_plan}`
   推弹窗（note 只能作补充说明，改 plan 字段确认即失效），客户
   确认后从 instruct status 取 `instruct_id`/`plan_id`/`ack_nonce`
   回传。TTL（NAS 版）：推送后 30 分钟内须确认，确认后 5 分钟内
   须消费，确认一次一用。`dry_run` 与正式共用同一 plan，
   **dry_run 只校验不消费确认**，同一确认可在确认后 5 分钟内
   接着用于正式 staged，不用重新推送；过期/参数变化才重推。
   参数格式见 `agent/install_debian.go` 的 `handleDebianInstall`。
   **当前版本引导写入（ESP/BCD）和重启未实现，只到 staged，
   不能跟客户说已刷完。**
5. `exec "命令"` 是高权限任意命令入口（守卫边界见开头），
   只在确有必要时用，客户界面会留操作记录（审计只记命令
   哈希），暂停远程控制后拒绝执行。

## Windows 精简优化（双系统达标时）

性能达标刷双系统时，保留的 Windows 可做精简优化（保留原授权，
不刷第三方精简镜像；未经真机验证）。接口（带配对令牌）：
`POST /system/windows/optimize`、`POST /system/windows/optimize/rollback`、
`GET /system/windows/optimize/status?detect=1`。
流程：先 `{options:[白名单id...], dry_run:true}` 拿分级判定+
预览+`required_plan`（未达标直接回原因、不给 plan）；原样推
`{danger:true, plan:required_plan}` 等客户本机确认；带
`instruct_id/plan_id/ack_nonce` 正式执行。执行前先建系统还原点
并把逐项快照落盘为记录（状态目录 `windows-optimize/`），
还原点建不成就中止、一样都不改。回滚用记录 id 同样
dry-run→确认→执行。暂停远程控制时一律拒绝；不要用 `exec`
手工改注册表/服务绕过这条链（无快照记录、无法回滚）。

## Debian 刷好后接管流程

前提说清：当前版本只到 `staged`，ESP/BCD 引导写入与重启未实现，
下面是引导写入启用后的接管闭环，**未经真机验证前不要对客户承诺**。
设计细节见 `docs/DEBIAN_INSTALL_DESIGN.md` 第 3 节。

### 刷机前先备好 agent 下载源（最容易断的一环）

Debian 首启靠 `agent_url` 下载 Linux agent（构建时已写死组网机密，
双击 exe 同批产物 `family-nas-agent-linux`）并校验 `agent_sha256`。

- GitHub Actions artifact 需登录才能下载、30 天过期，**不能直接当
  `agent_url`**。客服需把同批 linux 二进制放到短时签名 URL
  （如对象存储 presigned，几小时内过期），`agent_sha256` 取同批
  `SHA256SUMS.txt` 里 `family-nas-agent-linux` 那行。
- 二进制内嵌组网机密：禁止公开长期托管、禁止发公开链接；
  签名 URL 过期后首启下载失败会重试，换新 URL 需人工介入（见下）。
- `agent_url` 留空 = 首启只预置身份、不装 agent，必须人工补装，
  不要在无人值守场景留空。

### 首启自动回连（无需客户操作）

1. preseed `late_command` 预置 firstboot 脚本+oneshot 单元；
   首次开机脚本先把 carry-over 的 hostname/配对令牌/`tailscale.json`
   写进 `/var/lib/family-nas-agent/`（目录 0700、文件 0600），
   再下载校验 agent、写 `family-nas-agent.service`
   （开机自启、`Restart=always`），启动后自动加入组网。
2. 身份延续：hostname 与配对令牌与刷机前相同，客服不用重新配对；
   但 tsnet 节点是新注册，**尾网 100.x 地址可能变**，以 hostname
   为准在 Tailscale 后台找新设备，旧同名 Windows 设备确认离线后删除
   （不删新设备名可能被加后缀）。
3. `carry_over_config=false` 时令牌/hostname 都是新生成的，
   客户无显示器就拿不到新令牌——无人值守刷机不要关 carry-over。

### 拿到尾网地址+令牌注册后端

令牌用刷机前已登记的那个（carry-over 不变）；地址用新设备的 100.x：

```bash
# 后端同名登记会覆盖旧地址（令牌不变）
curl -X POST http://127.0.0.1:8899/customers \
  -H 'Content-Type: application/json' \
  -d '{"name":"客户名","host":"新100.x","token":"刷机前配对令牌","kind":"nas"}'
curl -X POST http://127.0.0.1:8899/customers/客户名/health
# 或 operator.py 直连：health 应回 os=linux；再 detect/exec 验令牌（401=令牌不对）
python operator.py --host 新100.x health
python operator.py --host 新100.x exec "uname -a; systemctl is-enabled family-nas-agent"
```

`health` 通 + 只读 `exec`（如上面 uname）能跑，只能说明远程
通道与令牌可用，不等于 NAS 已部署/可用。之后 NAS 服务
（Docker/Samba/Immich）**不会自动部署**：preseed 只建了 `/srv/*` 目录，
需客服按 `deploy/` 手动部署：装 Docker、跑 `init-nas-dirs.sh`、
填 `.env` 强密码再 `sudo bash deploy/up.sh`（Samba 默认起，
Immich 加 `--profile immich`；先过 check-env 门禁，直接
`docker compose up` 也会被 compose 内 env-check 拦弱密码）。
compose 编排清单已备（镜像钉版），但**不是一键部署、未经
真机验证**，拉镜像/国内镜像源等问题需现场处理，不要对客户
承诺刷完自动有 Samba/Immich。端口默认只绑 127.0.0.1，家里设备要用 Samba/Immich 时在 `.env` 设 `BIND_ADDR=小主机局域网IP`
再重启服务，不要在路由器做端口转发。不要跟客户说刷完即是 NAS。
备份/恢复走 `deploy/backup.sh` / `deploy/restore.sh`（包内含密码与配对令牌，
按机密保管），流程与演练清单见 `docs/BACKUP_RESTORE.md`；真机演练未做前
不要对客户承诺可恢复。

### 健康检查 / 心跳

- agent **没有主动心跳上报**。客服侧心跳 = 后端或 operator.py
  轮询尾网 8765 `/health`（不验令牌）；令牌有效性看 `detect`/`exec`。
- 本机侧（经 exec 或客户显示器）：`bash deploy/health-check.sh`
  查自启/运行/标记/权限/本地 `/health`/入网状态与尾网 IP，
  不打印令牌；退出码 0 才算健康。
- 断电重启自恢复靠三件套：systemd 开机自启 + `Restart=always`
  （含 `StartLimitIntervalSec=0` 防崩溃循环被打入 failed）+
  状态目录持久 tsnet 身份；Linux 版断网后进程内 10 秒自动重试。
  验收时真断电/重启一次，重启后 `health` 恢复才算过。

### 首启失败与回滚边界（如实跟客户说）

- **staged 前失败**：没改引导、没重启，Windows 无损，修好重试。
- **重启后没进安装器**：原 Windows 引导保留，启动热键
  （F12/F11/F8/ESC）选 Windows Boot Manager 回 Windows。
- **已清盘后失败**（安装中断/首启连不上）：Windows 与数据已删，
  **没有回滚到 Windows 的入口**，只能救援：先看
  `journalctl -u family-nas-firstboot -u family-nas-agent`；
  常见因：网线/DHCP、签名 URL 过期、组网机密过期或非 reusable、
  旧同名设备冲突。能进 Debian 本地终端时按
  `deploy/family-nas-firstboot.sh` 头部说明手动补装
  （`/etc/family-nas-firstboot.env` 写新签名 URL+SHA，chmod 600，
  或 U 盘拷贝二进制走 `AGENT_BIN_SRC`）；进不了系统用 Debian
  U 盘救援重装后再补装 agent。不要删状态目录/tsnet 强行重连，
  那会换身份、令牌作废。

## 手机刷 root 流程

1. 客户双击 phone-root exe、手机开 USB 调试插线。
2. `phone-status` 看 adb/fastboot 设备与电量：adb+fastboot 合计
   必须恰好一台（第二台任何状态/模式都拒绝校验/刷机登记），
   多台先拔掉多余设备。
3. `phone-detect` 看型号/版本/fingerprint/解锁状态/电量。
   不可解锁机型直接停，售前确认；小米解锁约 7 天且清数据，
   先备份。电量读不到或低于 50% 时备份校验拒绝，先充电
   再重新 detect（快照 30 分钟内有效，过期重新 detect）。
4. 刷入前必须有与手机完全同版本官方固件提取的原版备份，
   放客户电脑 `backup/<device>_<serial>/`（目录名与 detect
   精确一致）：boot/init_boot/vbmeta 必需，vendor_boot/dtbo
   能备尽备，双槽放 `*_a.img`/`*_b.img` 两槽都备。首次校验
   确认版本一致后 `phone-backup-verify --device 代号 --serial 序列号 --create-manifest`
   生成 manifest.json（fingerprint+每分区哈希/大小）；之后
   校验逐项复核，fingerprint/哈希不一致拒绝且不能覆盖盖章，
   版本不一致停手，不要强刷。校验通过自动生成同级 `.copy`
   第二副本与 flash-journal.json，任一步失败不放行。
5. **手机真刷未开放**：Magisk 安装/patch/解锁/刷入自动化均未
   实现，结构化刷机只有 dry-run 计划回显（`POST /phone/flash/plan`，
   `executable=false`/`danger_wired=false`，不执行命令、不消费
   danger 确认，计划 5 分钟过期；生成前复核 detect 新鲜度
   30 分钟+电量+单设备+备份哈希）。**不能靠 `exec` 手工刷**：
   `exec` 里已知的 fastboot/adb 刷入、解锁、擦除、sideload、进
   bootloader/recovery 等命令模式会被黑名单守卫拦截（只读
   devices/getvar 放行），但黑名单不保证穷尽所有写法（见
   开头），禁止尝试绕过。danger 弹窗确认 TTL（刷机版）：
   推送后 5 分钟内确认、确认后 5 分钟内消费（与 NAS 版推送后
   30 分钟不同，别混），且确认尚未接入任何真刷接口，不能拿
   确认当刷机授权。
6. journal 只登记手工步骤状态（不执行）：登记 running/done 前
   复核 detect 新鲜度（30 分钟）+电量+单设备，登记 done 另复核
   该分区镜像哈希；done 是终态不能改回 planned/failed；登记
   failed/planned 不受电量/连接门禁阻挡。`phone-flash-journal`
   读取只限备份根（绑定目录或 exe `backup/` 之下）。
7. 刷坏救援**只能在客户电脑本地终端手工执行**（cmd/PowerShell
   进 tools 目录逐条敲 rescue_plan 命令，不要经 `exec` 执行，
   已知刷入模式会被守卫拦截、绕过尝试更禁止）：`phone-flash-journal` 查 rescue_plan，命令带
   `-s <序列号>` 锁定本机、镜像路径带引号，按顺序刷回原厂镜像
   （dtbo→vendor_boot→init_boot→boot→recovery→vbmeta 最后，
   双槽对应刷，主副本坏用 `.copy`），全部成功后才
   `fastboot -s <序列号> reboot`。**自动回滚未实现**；半刷绝不
   重启、绝不拔线，保持 fastboot 重试同一分区，不要
   erase/format、不要改 vbmeta 验证标志。

## 给其他 AI 的交接话术

把本手册和 `tools/operator.py` 发给它，并说明：
「客户 exe 在 Tailscale 组网里提供 HTTP 接口 8765，
令牌头 X-Agent-Token。先装 Tailscale 加入客户组网，
再用 operator.py 按手册流程操作；危险操作走 danger 弹窗确认；
Debian 引导写入未实现（只到 staged），手机真刷未开放
（只有 dry-run 计划，exec 是黑名单守卫的任意命令入口、不是
沙箱，禁止靠它刷机或绕过结构化确认，救援只能客户电脑本地
手工执行），不要假装已完成。」
