# phone-root 远程刷机助手

独立 exe，和家庭 NAS 的 exe 分开维护。

## 客户使用
1. 下载 `phone-root-agent-windows.zip`，**先解压**再运行，不要在压缩包里直接双击
2. 双击解压出来的 `phone-root-agent.exe`，`tools/` 文件夹不要删（内含官方 platform-tools 的 adb/fastboot，工作流构建时自动打包）
3. 界面显示配对码，复制发给客服
4. 手机开 USB 调试，数据线连电脑，手机弹窗点“允许 USB 调试”
5. 按界面提示和客服弹窗操作（如关机后按音量下+电源进 fastboot）
6. 界面可暂停远程控制，操作记录可见

> 解锁 Bootloader 会清空手机全部数据，提前备份照片和微信。红色弹窗是高危确认，看清再勾选。

## 客服流程
1. 远程调 /phone/detect 检测型号/版本/解锁状态，型号版本不匹配必须停
2. 下载同版本官方固件，提取原版 boot/init_boot/vbmeta 备份到客户电脑 backup/ 目录
3. /phone/backup/verify 校验备份完整（防串包、魔数校验）后才继续
4. 修补 boot/init_boot，指挥客户进 fastboot，远程刷入
5. 刷坏时刷回 backup/ 里的原版分区恢复

## 注意
- 客户不需要自己安装 adb/fastboot，zip 里已带 tools/
- 版本对不上官方包就停，不硬刷
- 解锁清数据，提前让客户备份
