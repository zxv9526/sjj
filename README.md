# 家庭 NAS / 私聊小主机

客户流程：双击 exe → 界面显示配对码发客服 → Muse 远程检测硬件 → 客户确认安装 → 自动刷 Debian → agent 回连 → Muse 部署 NAS + 聊天 → 手机 App 登录。

## 目录结构
- `agent/`：`family-nas-agent` 代理程序源码（Windows / Linux / Android 同一份代码）
- `phone-root/`：`phone-root-agent` 远程刷机助手（独立 exe，与 NAS 版分开构建）
- `docs/DEBIAN_INSTALL_DESIGN.md`：Windows → Debian 无人值守刷机设计方案
- `deploy/`：`family-nas-agent.service`、`docker-compose.yml` 与 `init-nas-dirs.sh` 部署清单
- `tools/make_customer_exe.py`：生成嵌入客户一次性激活码的专属 exe（刷机版同目录含 `tools/` 时自动打包成客户 zip）
- `PLAN.md`：整体完善清单

## Android 端路线说明
- **当前已验证方案**：使用工作流产出的 `family-nas-agent-android-arm64` 二进制在 Termux 下运行（已在真机验证）。
- **APK 壳说明**：`android/` 目录目前仅保留基础 Gradle 占位工程（暂未将 `family-nas-agent-android-arm64` 打包进 `jniLibs` + 前台 Service + WebView）；在正式集成前，Android 端以 Termux 二进制方案为主。
