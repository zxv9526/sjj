# phone-root 远程刷机助手

独立 exe，和家庭 NAS 的 exe 分开维护。

## 客户使用
1. 下载 `phone-root-agent-windows.zip`，**先解压**再运行，不要在压缩包里直接双击
2. 双击解压出来的 `phone-root-agent.exe`，`tools/` 文件夹不要删（内含官方 platform-tools 的 adb/fastboot，工作流构建时自动打包）
3. 界面显示配对码，复制发给客服
4. 手机开 USB 调试，数据线连电脑，手机弹窗点“允许 USB 调试”
5. 按界面提示（显示“第 1/5 ~ 5/5 步”当前刷机阶段）和客服弹窗操作（如关机后按音量下+电源进 fastboot）
6. 界面可随时点“暂停远程控制”：正在执行的远程命令（含其子进程）、下载、手机检测立即取消，已确认的高危弹窗作废，客服连状态查询都会被拒绝；操作记录可见

> 解锁 Bootloader 会清空手机全部数据，提前备份照片和微信。红色弹窗是高危确认，看清再勾选。

## 客服流程（对应 `/phone/stage` 五步进度展示；Magisk 修补/解锁/刷入/验证尚未自动化，由客服经远程命令手工操作）
1. `detect`：远程调 `/phone/detect` 检测型号/版本/fingerprint/解锁状态/电量，型号版本不匹配必须停。adb+fastboot 合计必须恰好一台手机（第二台任何状态/模式都拒绝），电量读不到或低于 50% 时后续备份校验/刷机登记一律拒绝，先充电再重新 detect（detect 快照 30 分钟内有效）
2. `backup`：客服手工准备同版本官方原版分区到客户电脑 `backup/<device>_<serial>/`（目录名必须与 detect 精确一致）：`boot`/`init_boot`/`vbmeta` 必需缺一拒绝，`vendor_boot`/`dtbo` 能备尽备（有则校验记录、缺失明确记 `missing_optional`，在校验清单里明确要求时缺失也拒绝）；双槽机型放 `boot_a.img`/`boot_b.img` 等，两槽都校验，只有一槽记 `missing_slots`，无槽位与带槽位并存拒绝。首次校验须确认备份与手机当前版本（fingerprint）一致后带 `create_manifest=true` 生成 `manifest.json`（记录机型/序列号/fingerprint/每分区哈希+大小）；之后校验逐项复核 manifest，fingerprint 或哈希不一致直接拒绝且不能用 `create_manifest` 覆盖盖章。校验通过还会自动复制第二副本到同级 `<device>_<serial>.copy/` 并复核哈希、写 `flash-journal.json`（计划/分区/哈希/状态+救援命令顺序），任一步失败不放行。绑定 2 小时有效，换手机/OTA 后 fingerprint 变化自动作废，进入 `flash` 阶段前重新哈希复检主副本+第二副本+manifest；程序不自动提取分区
3. `patch`：客服手工下载同版本官方包（`/download` 强制 HTTPS+SHA256）并手工修补 `boot`/`init_boot`（未自动化）
4. `flash`：指挥客户进 fastboot，客服手工刷入修补镜像（未通过备份校验禁止进入 `flash` 阶段；无自动刷入代码，`/phone/stage` 标记 flash running/done 会被拒绝）。手工每刷完一个分区用 `POST /phone/flash/journal/step` 登记状态（登记 running/done 前复核单设备+电量；登记 failed 不受门禁阻挡并返回救援计划）
5. `verify`：客服手工重启验证 Root 与系统状态；刷坏时按 `GET /phone/flash/journal`（或备份目录 `flash-journal.json`）的 `rescue_plan` 顺序手工刷回原厂镜像：先 `fastboot devices` 确认恰好一台且序列号一致、核对 `product`/`current-slot`，再依次刷 dtbo→vendor_boot→init_boot→boot→recovery→vbmeta（vbmeta 最后，双槽按 `_a`/`_b` 对应刷，主副本损坏改用 `.copy` 第二副本），全部成功后才 `fastboot reboot`。**自动回滚未实现**；半刷状态绝不重启、绝不拔线，保持 fastboot 连接重试同一分区，不要 erase/format、不要加 `--disable-verity` 改 vbmeta

## 注意
- 客户不需要自己安装 adb/fastboot，zip 里已带 `tools/`（按 exe 同目录 `tools/` → `platform-tools/` → 系统 `PATH` 顺序查找）
- 组网机密构建时注入 exe（tag:customer + ACL 隔离），客户零输入；配对码持有者可完全控制本机，勿外泄。备份校验/高危弹窗是流程闸门，不是沙箱：持有配对码经 `/exec` 手工刷机不受它们强制约束，靠客服纪律与客户暂停权兜底
- `/exec` 启动的后台进程在命令结束/超时/暂停时会被整棵杀掉（Windows Job Object），不要靠 exec 后台挂常驻进程；程序单实例运行，重复双击只会打开已有界面
- 手工放的 `activation.txt`/`hc2.txt`（明文组网机密）在连接成功后会被程序删除
- 版本对不上官方包就停，不硬刷
- 解锁清数据，提前让客户备份
