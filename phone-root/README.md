# phone-root 远程刷机助手

独立 exe，和家庭 NAS 的 exe 分开维护。

## 打包与分发（客户免装驱动命令行）
- GitHub Actions 工作流会自动下载官方 Windows `platform-tools`（含 `adb.exe`、`fastboot.exe` 及依赖 DLL）放进 `tools/`，并输出即用压缩包 `phone-root-agent-windows.zip`。
- 使用 `tools/make_customer_exe.py` 生成客户专属 exe 时，若源 `phone-root-agent.exe` 同目录存在 `tools/`，脚本会自动同步生成 `<客户名>.zip`（内含专属 exe 与 `tools/`），直接发给客户解压双击即可。

## 流程（对应 `/phone/stage` 五步状态机）
1. `detect`：客户电脑双击专属 exe（激活码嵌入），插上手机并允许 USB 调试，把配对码发给客服；Muse 调 `/phone/detect` 检测型号/版本/解锁状态
2. `backup`：提取同版本官方原厂 `boot` / `init_boot` / `vendor_boot` / `vbmeta` 到客户电脑 `backup/<device>_<serial>/`，通过 `/phone/backup/verify` 魔数与校验后才放行下一步
3. `patch`：下载同版本镜像（`/download` 自动校验 SHA256）并修补 Root 镜像
4. `flash`：客服弹窗指导客户进 fastboot，远程刷入修补镜像（未过备份校验前状态机禁止进入 `flash`）
5. `verify`：重启验证 Root 与系统状态；若刷坏，用 `backup/` 中的原版分区刷回恢复

## 注意
- 程序启动时按 `exe 同目录 tools/` → `platform-tools/` → 系统 `PATH` 顺序自动查找 `adb.exe`/`fastboot.exe`
- 版本对不上官方包就停，不硬刷
- 解锁清数据，提前让客户备份
