# 家庭 NAS / 私聊小主机

客户流程：双击 `family-nas-agent.exe` → 把页面上的配对码发给客服 → 客服远程检测硬件 → 客户按弹窗确认清空硬盘并安装 → 自动安装 Debian → 重启后自动回连 → 客服部署 NAS 与家庭聊天服务 → 手机 App 登录使用。

## 客户操作指南（免命令行）
1. **准备硬件**：小主机插好电源和网线，提前备份原 Windows 硬盘里的个人重要文件（安装 Debian 会清空整块目标硬盘）。需自备显示器/电视或 U 盘之一用于必要时查看画面或救援。
2. **启动程序**：双击运行 `family-nas-agent.exe`，浏览器会自动打开操作页（若提示非管理员，点红色框里的 **“一键以管理员身份重启”** 并在系统弹窗点“是”）。
3. **发配对码给客服**：当顶部状态变为绿色 **“已连接客服”** 后，点 **“复制配对码”** 发给客服，保持窗口打开不要关闭。
4. **控制权在您手里**：可随时点击 **“暂停远程控制”**（立即阻断新命令并取消正在进行的下载）或 **“退出程序”**；危险清盘操作必须勾选“我已知晓风险并已做好备份”并等待 5 秒确认。
5. **异常处理**：若安装中断或无法开机，按小主机开机启动热键（常见 `F12` / `F11` / `F8` / `ESC`）或用另一台电脑制作 Debian U 盘启动救援（详见 `docs/DEBIAN_INSTALL_DESIGN.md`）。

## 目录结构
- `agent/`：`family-nas-agent` 代理程序源码（Windows / Linux / Android 同一份代码）
- `phone-root/`：`phone-root-agent` 远程刷机助手（独立 exe，与 NAS 版分开构建，见 `phone-root/README.md`）
- `docs/DEBIAN_INSTALL_DESIGN.md`：Windows → Debian 无人值守刷机设计方案与参数说明
- `deploy/`：`family-nas-agent.service`、`docker-compose.yml` 与 `init-nas-dirs.sh` 部署清单
- `tools/make_customer_exe.py`：生成嵌入客户一次性激活码的专属 exe（刷机版同目录含 `tools/` 时自动打包成客户 zip）
- `PLAN.md`：整体完善清单

## Android 端路线说明
- **当前已验证方案**：使用工作流产出的 `family-nas-agent-android-arm64` 二进制在 Termux 下运行（已在真机验证）。
- **APK 壳说明**：`android/` 目录目前仅保留基础 Gradle 占位工程（暂未将 `family-nas-agent-android-arm64` 打包进 `jniLibs` + 前台 Service + WebView）；在正式集成前，Android 端以 Termux 二进制方案为主。
