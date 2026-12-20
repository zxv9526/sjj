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

## 客服流程（对应 `/phone/stage` 五步进度展示；Magisk 修补/解锁/刷入/验证尚未自动化，**真刷未开放**：结构化刷机只有 `POST /phone/flash/plan` dry-run 计划回显，`/exec` 里的 fastboot/adb 刷入、解锁、擦除、sideload、进 bootloader 等子命令一律拦截）
1. `detect`：远程调 `/phone/detect` 检测型号/版本/fingerprint/解锁状态/电量，型号版本不匹配必须停。adb+fastboot 合计必须恰好一台手机（第二台任何状态/模式都拒绝；任一工具枚举超时/报错/输出解析失败按“设备数未知”拒绝继续，绝不等于 0 台）；机型名/序列号/fingerprint/版本/当前槽位（A/B 的 `_a`/`_b` 或明确非 A/B）任一读不到，后续备份校验拒绝，电量读不到或低于 50% 时后续备份校验/刷机登记一律拒绝，先充电再重新 detect（detect 快照 30 分钟内有效）
2. `backup`：客服手工准备同版本官方原版分区到客户电脑 `backup/<device>_<serial>/`（目录名必须与 detect 精确一致）：`boot`/`init_boot`/`vbmeta` 必需缺一拒绝，`vendor_boot`/`dtbo` 能备尽备（有则校验记录、缺失明确记 `missing_optional`，在校验清单里明确要求时缺失也拒绝）；`recovery` 有则机会扫描校验记录、缺失不记（多数 A/B 机型无独立 recovery），manifest 含 recovery 条目时逐项复核不误拒；双槽机型放 `boot_a.img`/`boot_b.img` 等，两槽都校验，只有当前槽时记另一槽 `missing_slots`（只有另一槽拒绝），无槽位与带槽位并存拒绝。首次校验须确认备份与手机当前版本（fingerprint）一致后带 `create_manifest=true` 生成 `manifest.json`（记录机型代号/机型名/序列号/fingerprint/固件版本/当前槽位/每分区哈希+大小，必需分区 boot/init_boot/vbmeta 必须齐全且覆盖当前槽，只有另一槽镜像拒绝）；之后校验逐项复核 manifest，机型/序列号/fingerprint/版本/槽位或哈希任一不一致直接拒绝且不能用 `create_manifest` 覆盖盖章，残缺 manifest 不能合并盖章。备份目录/镜像/manifest/journal/第二副本任一是符号链接都拒绝（防链接指向别的手机备份或目录外文件）。校验通过还会自动复制第二副本到同级 `<device>_<serial>.copy/` 并复核哈希、写 `flash-journal.json`（计划/分区/哈希/状态+救援命令顺序），任一步失败不放行。绑定 2 小时有效，换手机/OTA 后 fingerprint 变化自动作废，进入 `flash` 阶段前重新哈希复检主副本+第二副本+manifest；程序不自动提取分区
3. `patch`：客服手工下载同版本官方包（`/download` 强制 HTTPS+SHA256）并手工修补 `boot`/`init_boot`（未自动化）
4. `flash`：**真刷未开放**。`POST /phone/flash/plan` 只生成 dry-run 计划（请求 `{"serial":"...","steps":[{"partition":"boot","image_name":"patched-boot.img","image_sha256":"<64hex>"}]}`）：回显目标序列号/机型/版本/槽位、每步解析到的当前槽分区与备份覆盖，带 `dry_run=true`/`executable=false`/`danger_wired=false`/`flash_execution_wired=false`，不执行任何 fastboot 命令、不消费 danger 确认；无有效备份绑定、绑定与 detect 不一致、单设备枚举超时/解析失败、电量不足、分区未知/重复/另一槽/无备份覆盖都拒绝生成计划。未通过备份校验禁止进入 `flash` 阶段，`/phone/stage` 标记 flash running/done 会被拒绝。journal 步骤登记 `POST /phone/flash/journal/step` 仍只是记录（登记 running/done 前复核 detect 新鲜度 30 分钟+电量+单设备，登记 done 另复核该分区镜像哈希；状态机合法跳转、done 为终态不可改回；登记 failed/planned 不受门禁阻挡，failed 返回救援计划）。dry-run 计划生成同样复核 detect 新鲜度+电量，计划 5 分钟过期
5. `verify`：客服手工重启验证 Root 与系统状态；刷坏时按 `GET /phone/flash/journal`（读取只限备份根：绑定目录或 exe `backup/` 之下；或直读备份目录 `flash-journal.json`）的 `rescue_plan` 顺序手工刷回原厂镜像（注意：救援只能在客户电脑本地终端手工执行，经 `/exec` 执行会被黑名单拦截，自动回滚与结构化真刷都未实现）：先 `fastboot devices` 确认恰好一台且序列号一致，再用带 `-s <序列号>` 的命令核对 `product`/`current-slot` 并依次刷 dtbo→vendor_boot→init_boot→boot→recovery→vbmeta（vbmeta 最后，双槽按 `_a`/`_b` 对应刷，镜像路径带引号，主副本损坏改用 `.copy` 第二副本），全部成功后才 `fastboot -s <序列号> reboot`。**自动回滚未实现**；半刷状态绝不重启、绝不拔线，保持 fastboot 连接重试同一分区，不要 erase/format、不要加 `--disable-verity` 改 vbmeta

## 注意
- 客户不需要自己安装 adb/fastboot，zip 里已带 `tools/`（按 exe 同目录 `tools/` → `platform-tools/` → 系统 `PATH` 顺序查找）
- 组网机密构建时注入 exe（tag:customer + ACL 隔离），客户零输入；配对码持有者可完全控制本机，勿外泄。备份校验/高危弹窗是流程闸门，不是沙箱；但 `/exec` 黑名单已拦截 fastboot/adb 刷入、解锁（flashing/oem unlock）、boot、flashall、format、erase、sideload、进 bootloader/recovery 等子命令（含大小写/路径/引号/拼接/变量/编码载荷等常见绕过，只读 devices/getvar 放行），真刷只能等结构化接口接入。高危弹窗可拒绝（拒绝后不能再确认/消费同一弹窗）、会过期（确认 TTL 统一 5 分钟：推送后 5 分钟未确认或确认后 5 分钟未消费即失效，与 dry-run 计划 TTL 一致），状态查询含 `rejected`/`expired`/`expires_at` 与 `danger_wired=false` 未接入标注
- `/exec` 启动的后台进程在命令结束/超时/暂停时会被整棵杀掉（Windows Job Object），不要靠 exec 后台挂常驻进程；程序单实例运行，重复双击只会打开已有界面
- 手工放的 `activation.txt`/`hc2.txt`（明文组网机密）在连接成功后会被程序删除
- 版本对不上官方包就停，不硬刷
- 解锁清数据，提前让客户备份
