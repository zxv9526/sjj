# 家庭 NAS / 私聊小主机

把闲置小主机刷成 Debian，作家庭 NAS 和家庭聊天服务器。客户不需要敲命令行，客服远程完成检测、安装和部署。

> **当前状态（2026-12-20，开发/测试中，未真机验收）**：组网、远程检测、弹窗确认、家庭聊天/文件、APK 界面已在云端与同机 Termux 后端测试；**Debian 引导写入（ESP/BCD）与重启尚未实现**，安装流程目前只到 staged（准备好 preseed/镜像校验），**还不能真正刷入 Debian**；Debian 首次开机自动回连的代码已写好但**未经真机验证**；**手机刷 root 真刷未开放**（只有检测、原厂备份校验、dry-run 刷机计划与 journal 登记，Magisk 修补/解锁/刷入未自动化，`exec` 已知刷入命令模式会被黑名单守卫拦截（非沙箱、不保证穷尽，禁止绕过），救援只能在客户电脑本地终端手工执行）；双系统（保留 Windows + Debian）目前只有检测分级与 APK 长按 BootNext 一次性切换的代码，Debian 安装本身仍只到 staged、未经真机验证，不能承诺可装双系统；语音/视频通话为**界面占位（开发中，WebRTC 未接入，还不能通话）**；APK 默认 debug 签名测试包（配齐 release 签名 Secret 后 CI 自动改出 release 签名包并验签，未配时产物明确标注 debug）；组网令牌按用户决定先保留构建注入写死。真机验收（Windows 小主机刷 Debian、真手机刷 root）完成前，不要当成可售卖的刷机服务。进度以 `PLAN.md` 为准。

## 客户使用说明

### 准备
- 小主机一台，插好网线（有线网络更稳），接通电源
- 至少要有电视/显示器或 U 盘之一：没显示器又没 U 盘刷不了系统
- 提前备份小主机里的照片、文件等重要数据

> **整盘清空警告**：安装 Debian 会清空小主机整块硬盘，原 Windows 和里面的文件都会没了。没备份不要点确认。

### NAS 版（`family-nas-agent.exe`）
1. 组网令牌按用户决定先保留构建注入写死：客服构建 exe 时已写死，客户不用注册 Tailscale、不用填任何机密，双击即自动加入客服组网（ACL 隔离：只有客服能连你的机器，客户之间互连不上）
2. 手机和小主机连**同一个 WiFi/同一个路由器**（小主机插网线、手机连该路由器 WiFi 也可以），手机端会自动查找局域网里的小主机；找不到先看下面“路由器 AP 隔离排查”
3. 双击 exe，浏览器会自动打开首次配置窗口（SmartScreen 拦截时点“更多信息 → 仍要运行”）。窗口里有：当前状态、配对码、管理员选项、暂停/恢复远程控制按钮。打开后会自动连接组网
4. 不用填机密（管理员选项仅客服调试/换网时用，客户不要改，改了会脱离客服组网、客服连不上）
5. 界面显示配对码，点复制后发给客服。客服远程协助可在界面/APK 设置里随时开关，关后客服无法远程操作
6. 如果界面提示需要管理员权限，点“一键以管理员身份重启”，在系统弹窗点“是”
7. 保持程序不要关，等客服远程检测硬件
8. 客服推送确认弹窗时看清内容再点；红色弹窗是清盘等高危操作，确认已备份再勾选确认
9. 安装过程界面会显示进度，期间不要断电、不要拔网线
10. （规划中，未真机验证）刷好 Debian 重启后自动回连：设计为首次开机小主机自己下载 agent、校验后开机自启，并沿用刷机前的组网机密、主机名和配对码。**目前引导写入未完成，这一步还走不通**，不要按已刷好处理；真机验证通过后本说明再更新

### 刷机版（`phone-root-agent-windows.zip`）
> **手机真刷未开放**：当前刷机版只能远程检测手机、校验原厂分区备份、生成 dry-run 刷机计划和登记 journal，**还不能真正刷入 Root**（Magisk 修补/解锁/刷入未自动化，远程 `exec` 里已知刷入命令模式会被黑名单守卫拦截，非沙箱、不保证穷尽，禁止绕过）。真机验收并开放结构化真刷前，不要当成可售卖的刷 root 服务；刷坏救援只能在客户电脑本地终端按 rescue_plan 手工执行。
1. 下载 zip 后**先解压**，不要在压缩包里直接运行
2. 双击解压出来的 `phone-root-agent.exe`（`tools/` 文件夹不要删，里面是 adb/fastboot）
3. 界面显示配对码，复制发给客服
4. 手机开 USB 调试，用数据线连电脑，手机弹窗点“允许 USB 调试”
5. 按界面提示（会显示第 1~5 步进度）和客服弹窗操作（如按键进 fastboot）

> **解锁清数据警告**：手机解锁 Bootloader 会清空手机全部数据，提前备份照片和微信。

### 双系统说明（保留 Windows + Debian，未真机验证）
- 检测分级：内存 ≥8GB、空闲空间 ≥80GB、UEFI 引导且 BitLocker 已确认关闭时才建议双系统；任一不满足（或 BitLocker 状态未知）只建议整盘 Debian，不强行缩分区。
- 切换方式：APK 家庭页双系统卡片**长按**切换（防误触），本机确认后只设一次性 BootNext（下次开机进目标系统，不改默认启动项）；目标系统起不来时下次重启自动回默认系统。
- 现状边界：Debian 引导写入/安装仍只到 staged（见顶部状态），双系统安装路径与 BootNext 切换都**未经真机验证**；整盘安装会清空硬盘（见上方警告），双系统缩分区同样有数据风险，先备份。真机验证前不要对客户承诺可装/可切双系统。

### 暂停远程控制
界面上有“暂停远程控制”按钮：点后客服不能再执行新命令、检测或推送弹窗，正在下载的安装文件也会取消，操作记录里能看到客服做过什么；正在运行的命令会被取消。暂停状态会保存，程序重启后仍保持暂停。需要继续时点“恢复远程控制”。刷机版暂停更严：连状态查询（health/手机状态/弹窗状态/journal）都会被拒绝，已确认的高危弹窗作废，恢复后须重新确认。

### 路由器 AP 隔离排查（手机找不到小主机时）
手机和小主机在同一 WiFi 下仍自动查找不到，多半是路由器把设备互相隔离了，逐项检查：
- 手机不要连访客 WiFi（Guest），要和小主机在同一个局域网；小主机插网线时，网线要插在手机所连的同一个路由器上，不要隔一层光猫/二级路由
- 进路由器后台关闭“AP 隔离 / 客户端隔离 / 无线隔离”（不同品牌叫法不同，常在无线设置或访客网络设置里）
- 手机关掉 VPN/代理类 App，并关掉“智能切换移动数据/WLAN+”，避免手机绕开局域网
- 2.4G 和 5G 两个频段一般互通；若路由器开了双频隔离或访客隔离，改连同一频段再试
- 仍找不到时，按手机端界面提示手动输入小主机的局域网 IP（可在路由器后台的已连接设备列表里看），或截图发客服

### 常见问题与异常恢复
- 双击没反应：可能已在运行，会自动打开已有界面，不要反复双击
- 连接失败：检查网线/WiFi 是否联网，点界面“重新连接”
- 配对码复制不了：手动选中复制，或截图发客服
- （真机验证后适用）刷完 Debian 长时间不回连：确认网线/电源没动、路由器能上网；Tailscale 后台设备列表里旧的同名设备可删掉，避免新设备名字被加后缀
- 刷机中断或无法进入系统：开机按主板启动热键（`F12` / `F11` / `F8` / `ESC`）选回 Windows Boot Manager，或参考 `docs/DEBIAN_INSTALL_DESIGN.md` 用 U 盘引导救援

## Android 端路线说明
- **APK 安装包（推荐；未配 release 签名 Secret 时为 debug 测试包，配齐后 CI 出 release 签名包）**：工作流 `agent-apk` 产物已将 `libnasagent.so`（`arm64-v8a` 与 `x86_64`）打包进 `android/` 工程，内置前台服务 `AgentService` 与原生界面（聊天、家庭成员、文件、AI、设置、局域网自动发现小主机与下发组网配置）。语音/视频/多人视频通话目前只是界面占位（入口已标注“开发中”），还不能真正通话。
- **文件页**：连接小主机并加入家庭后，可浏览小主机文件（照片/视频/文档/音乐/下载/备份六个分类文件夹）、看存储容量、搜索、上传（单文件最大 2GB，同名自动改名不覆盖）、下载到手机「下载」目录、新建文件夹、重命名、删除。文件存在小主机 `/srv/nas`（与 Samba 共享同一目录，电脑共享里看到的是同一份）；刷机前/Termux 测试时存在 agent 状态目录 `files/`。程序/脚本类文件（exe 等）不允许上传，分类文件夹不能改名删除。
- **Termux 二进制方案**：`agent-binaries` 中的 `family-nas-agent-android-arm64` 也可继续直接在 Termux 下运行（已在真机验证），适合不装 APK 的场景。

## 目录说明
- `agent/` NAS 版代理（Windows/安卓/Linux 同一份 Go 代码）
- `phone-root/` 手机刷机版代理，独立 exe（说明见 `phone-root/README.md`）
- `docs/DEBIAN_INSTALL_DESIGN.md` Windows → Debian 无人值守安装方案与 U 盘救援说明
- `deploy/` Debian 上 NAS 服务部署清单（`docker-compose.yml` 编排已备：Samba 默认起、Immich 可选 profile，`init-nas-dirs.sh`、`check-env.sh`、`up.sh`、`backup.sh`/`restore.sh`、`family-nas-agent.service`；需客服手动部署、不是一键、未经真机验证；`.env` 含明文密码，chmod 600 且不要提交；端口默认只绑 127.0.0.1，局域网访问在 `.env` 设 `BIND_ADDR=小主机局域网IP`；备份/恢复说明见 `docs/BACKUP_RESTORE.md`）
- `tools/operator.py` 客服备用操作工具（手册见 `docs/OPERATOR_MANUAL.md`）；`tools/make_customer_exe.py` 已下线
- 组网令牌按用户决定先保留构建注入写死：构建时从仓库 Secret `TS_AUTHKEY` 注入 exe/APK（带 tag:customer，ACL 隔离），客户零输入
- `PLAN.md` 完善清单
- `REQUIREMENTS.txt` 项目既定决定
- `MUSE_REVIEW.txt` 审查建议

构建：推送 GitHub 后由 Actions 工作流构建（先过 check job）。含注入令牌的 exe/APK 产物仅限 main（main push 或在 main 上手动 workflow_dispatch，非 main 手动 dispatch 也不出含机密产物）；PR 与非 main 只跑检查（含不注入机密、不上传产物的 APK 编译检查，arm64-v8a 与 x86_64 都编），拿不到机密。APK 的 versionCode 取 CI 运行号递增；配齐四个 Android 签名 Secret 时出 release 签名包并验签，未配时明确标注 debug 测试包；证书指纹与期望值比对（仓库 Variable/Secret `ANDROID_RELEASE_CERT_SHA256`，配了不符直接失败不上传，未配明确 warning 且 BUILD_INFO 标注未核对）；`TS_AUTHKEY` 为空或非 `tskey-auth-` 前缀时构建直接失败。刷机版产物为含固定版本 platform-tools（r37.0.1，SHA256 校验）的 zip；产物名：`agent-binaries` 含 `family-nas-agent.exe`/`family-nas-agent-linux`/`family-nas-agent-android-arm64`/`phone-root-agent.exe`/`phone-root-agent-windows.zip` 及 `binaries-SHA256SUMS.txt`/`binaries-BUILD_INFO.txt`，`agent-apk` 含 APK 及 `apk-SHA256SUMS.txt`/`apk-BUILD_INFO.txt`（记录 APK 签名证书 SHA-256 指纹与是否已与期望值核对，取不到写 unknown），exe 未签名（见顶部状态说明）。
