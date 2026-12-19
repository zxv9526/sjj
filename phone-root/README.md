# phone-root 远程刷机助手

独立 exe，和家庭 NAS 的 exe 分开维护。

## 客户使用
1. 下载 `phone-root-agent-windows.zip`，**先解压**再运行，不要在压缩包里直接双击
2. 双击解压出来的 `phone-root-agent.exe`，`tools/` 文件夹不要删（内含官方 platform-tools 的 adb/fastboot，工作流构建时自动打包）
3. 界面显示配对码，复制发给客服
4. 手机开 USB 调试，数据线连电脑，手机弹窗点“允许 USB 调试”
5. 按界面提示（显示“第 1/5 ~ 5/5 步”当前刷机阶段）和客服弹窗操作（如关机后按音量下+电源进 fastboot）
6. 界面可随时点“暂停远程控制”（正在下载的文件也会立即取消），操作记录可见

> 解锁 Bootloader 会清空手机全部数据，提前备份照片和微信。红色弹窗是高危确认，看清再勾选。

## 客服流程（对应 `/phone/stage` 五步进度展示；Magisk 修补/解锁/刷入/验证尚未自动化，由客服经远程命令手工操作）
1. `detect`：远程调 `/phone/detect` 检测型号/版本/解锁状态，型号版本不匹配必须停
2. `backup`：客服手工准备同版本官方原版 `boot` / `init_boot` / `vbmeta`（必需，`vendor_boot` 按机型追加）到客户电脑 `backup/<device>_<serial>/`，经 `/phone/backup/verify` 校验（绑定设备/哈希，2 小时有效）后才继续；程序不自动提取分区
3. `patch`：客服手工下载同版本官方包（`/download` 强制 HTTPS+SHA256）并手工修补 `boot`/`init_boot`（未自动化）
4. `flash`：指挥客户进 fastboot，客服手工刷入修补镜像（未通过备份校验禁止进入 `flash` 阶段；无自动刷入代码）
5. `verify`：客服手工重启验证 Root 与系统状态；刷坏时手工刷回 `backup/` 原版分区恢复

## 注意
- 客户不需要自己安装 adb/fastboot，zip 里已带 `tools/`（按 exe 同目录 `tools/` → `platform-tools/` → 系统 `PATH` 顺序查找）
- 组网机密构建时注入 exe（tag:customer + ACL 隔离），客户零输入；配对码持有者可完全控制本机，勿外泄
- 版本对不上官方包就停，不硬刷
- 解锁清数据，提前让客户备份
