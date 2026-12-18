# 家庭 NAS / 私聊小主机

把闲置小主机刷成 Debian，作家庭 NAS 和家庭聊天服务器。客户不需要敲命令行，客服远程完成检测、安装和部署。

## 客户使用说明

### 准备
- 小主机一台，插好网线（有线网络更稳），接通电源
- 至少要有电视/显示器或 U 盘之一：没显示器又没 U 盘刷不了系统
- 提前备份小主机里的照片、文件等重要数据

> **整盘清空警告**：安装 Debian 会清空小主机整块硬盘，原 Windows 和里面的文件都会没了。没备份不要点确认。

### NAS 版（`family-nas-agent.exe`）
1. 组网自配：先自己到 tailscale.com 注册账号，在后台 Settings → Keys 生成机密（auth key）。我们不提供组网账号，网络是你自己的
2. 双击 exe，浏览器会自动打开界面（SmartScreen 拦截时点“更多信息 → 仍要运行”），在“管理员选项”填你的机密保存（控制面留空；自建 Headscale 才填）
3. 界面显示配对码，点复制后发给客服。客服远程协助可在界面/APK 设置里随时开关，关后客服无法远程操作
3. 如果界面提示需要管理员权限，点“一键以管理员身份重启”，在系统弹窗点“是”
4. 保持程序不要关，等客服远程检测硬件
5. 客服推送确认弹窗时看清内容再点；红色弹窗是清盘等高危操作，确认已备份再勾选确认
6. 安装过程界面会显示进度，期间不要断电、不要拔网线

### 刷机版（`phone-root-agent-windows.zip`）
1. 下载 zip 后**先解压**，不要在压缩包里直接运行
2. 双击解压出来的 `phone-root-agent.exe`（`tools/` 文件夹不要删，里面是 adb/fastboot）
3. 界面显示配对码，复制发给客服
4. 手机开 USB 调试，用数据线连电脑，手机弹窗点“允许 USB 调试”
5. 按界面提示（会显示第 1~5 步进度）和客服弹窗操作（如按键进 fastboot）

> **解锁清数据警告**：手机解锁 Bootloader 会清空手机全部数据，提前备份照片和微信。

### 暂停远程控制
界面上有“暂停远程控制”按钮：点后客服不能再执行命令、检测或推送弹窗，正在下载的安装文件也会立即取消，操作记录里能看到客服做过什么。需要继续时点“恢复远程控制”。

### 常见问题与异常恢复
- 双击没反应：可能已在运行，会自动打开已有界面，不要反复双击
- 连接失败：检查网线/WiFi 是否联网，点界面“重新连接”
- 配对码复制不了：手动选中复制，或截图发客服
- 刷机中断或无法进入系统：开机按主板启动热键（`F12` / `F11` / `F8` / `ESC`）选回 Windows Boot Manager，或参考 `docs/DEBIAN_INSTALL_DESIGN.md` 用 U 盘引导救援

## Android 端路线说明
- **当前已验证方案**：使用工作流产出的 `family-nas-agent-android-arm64` 二进制在 Termux 下运行（已在真机验证）。
- **APK 壳说明**：`android/` 目录目前仅保留基础 Gradle 占位工程（暂未将 `family-nas-agent-android-arm64` 打包进 `jniLibs` + 前台 Service + WebView）；在正式集成前，Android 端以 Termux 二进制方案为主。

## 目录说明
- `agent/` NAS 版代理（Windows/安卓/Linux 同一份 Go 代码）
- `phone-root/` 手机刷机版代理，独立 exe（说明见 `phone-root/README.md`）
- `docs/DEBIAN_INSTALL_DESIGN.md` Windows → Debian 无人值守安装方案与 U 盘救援说明
- `deploy/` Debian 上 NAS/聊天服务部署清单（`docker-compose.yml`、`init-nas-dirs.sh`、`family-nas-agent.service`）
- 组网机密由客户自己注册 Tailscale 后在管理员选项配置（本机 `tailscale.json`，0600），构建不再注入任何 auth key
- `PLAN.md` 完善清单
- `REQUIREMENTS.txt` 项目既定决定
- `MUSE_REVIEW.txt` 审查建议

构建：推送 GitHub 后由 Actions 工作流构建 exe/APK，刷机版产物为含 platform-tools 的 zip。
