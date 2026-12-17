# phone-root 远程刷机助手

独立 exe，和家庭 NAS 的 exe 分开维护。

## 流程
1. 客户电脑双击专属 exe（激活码嵌入），显示配对码发给客服
2. 客户手机开 USB 调试，数据线连电脑
3. Muse 远程调 /phone/detect 检测型号/版本/解锁状态
4. 下载同版本官方固件，提取原版 boot/init_boot/vbmeta 备份到客户电脑 backup/ 目录
5. 修补 boot 后指挥客户进 fastboot，远程刷入
6. 刷坏时刷回 backup/ 里的原版分区恢复

## 注意
- tools/ 目录放 adb.exe、fastboot.exe（platform-tools），随 exe 一起发给客户
- 版本对不上官方包就停，不硬刷
- 解锁清数据，提前让客户备份
