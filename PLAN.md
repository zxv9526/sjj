# 家庭 NAS / 私聊小主机项目完善清单

## 已完成（2026-12-19，CI/deploy 项更新于 2026-12-20）
- tsnet 组网 + 远程执行、弹窗指令、暂停远程（配置持久化）、操作记录
- 两个独立 exe（NAS / 手机刷机）；组网令牌按用户决定先保留构建注入写死：构建时从仓库 Secret `TS_AUTHKEY` 注入 exe/APK（tag:customer + ACL 隔离，客户零输入）
- 内置家庭聊天与媒体收发（`:8765` / `:8766`）、UDP `:8767` + 子网扫描局域网发现、局域网管理员首次下发组网配置
- 硬件检测、刷机检测、备份校验、下载校验、版本号注入；双系统检测分级
  + Windows 精简优化（达标刷双系统时保留原 Windows/授权做可逆精简：
  固定白名单项、dry-run 绑快照 danger plan、还原点失败中止、记录回滚、
  APK/本地 UI 入口；未经真机验证，双系统安装真写入仍未开放）
  （内存/空间/UEFI/BitLocker）+ APK 长按 BootNext 一次性切换代码（安装路径
  仍只到 staged、未真机验证）；phone-root 真刷未开放：dry-run 刷机计划、
  journal 状态机（done 终态+哈希复核）、救援命令带 -s/路径引号且只能客户
  电脑本地手工执行、plan/journal/stage 复核 detect 新鲜度 30 分钟+电量；
  TTL 分口径：刷机版 danger 推送后 5 分钟确认/确认后 5 分钟消费、
  flash plan 5 分钟过期；NAS 版 danger 推送后 30 分钟确认/确认后
  5 分钟消费，Debian dry_run 只校验不消费确认（同一确认可接着正式
  staged），staged preseed 2 小时过期清理
- Debian 安装骨架：前置硬校验、danger 确认、preseed（预置用户/固件/目标盘）、
  kernel/initrd 下载校验；设计文档 docs/DEBIAN_INSTALL_DESIGN.md
- Debian 侧 agent 回连（代码）：`agent_url`/`agent_sha256`/`carry_over_config`
  请求字段、preseed late_command 嵌入 firstboot 脚本（下载校验 agent、
  写 systemd 服务、预置 hostname/token/tailscale.json 同名同配对码回连、
  幂等重试与 done 标记）；待真机验证，自动更新未做
- APK 已集成 `libnasagent.so`（`arm64-v8a`/`x86_64`）与 `AgentService`，提供聊天/家庭/设置/自动发现与下发界面
- platform-tools 固定版本 r37.0.1 + SHA256 校验后打包进刷机版 zip，客户不用自装 adb/fastboot
- CI check job（vet/test + tools/deploy/YAML 校验 + shellcheck 轻量检查 + check-env 强/弱密码门禁自测）、
  产物 SHA256SUMS/BUILD_INFO、TS_AUTHKEY 为空或非 `tskey-auth-` 前缀格式时构建直接失败（不打印值）；机密一律经 env 传入、
  run 脚本不做表达式插值；含机密产物仅 main push/workflow_dispatch，PR/非 main push
  只跑检查与无机密 APK 编译（不上传）；APK versionCode 取 CI 运行号递增并 aapt 核对；
  release 签名条件化（四 Secret 齐全才 assembleRelease+验签，缺失明确标注 debug，
  配一半直接失败）；含机密 job 限 main（workflow_dispatch 也须在 main 上），
  checkout 不留凭据，apk-check 补 x86_64，apk-BUILD_INFO 记录证书指纹
  并与期望值比对（仓库 Variable/Secret `ANDROID_RELEASE_CERT_SHA256`，
  配了不符/非 release/取不到指纹直接失败不上传，未配明确 warning
  且 BUILD_INFO 标注未核对）；
  客服备用工具 tools/operator.py + docs/OPERATOR_MANUAL.md
- deploy 收紧：端口默认只绑 127.0.0.1（`.env` 设 BIND_ADDR 放行局域网）、compose 内
  env-check 门禁拦弱密码（up.sh 为推荐入口）、镜像具体版本钉版 + digest 覆盖校验
  （digest 须实拉抄录，未编造）、backup.sh/restore.sh + docs/BACKUP_RESTORE.md
  （逐文件 SHA256 校验、symlink/hardlink 条目拒绝、恢复前停服务+
  恢复前快照（覆盖前快照当前数据/.env，失败中止，RESTORE_DB 导入前
  先导出当前库进快照）、备份默认停写者（Samba/Immich server）后
  pg_dump 再拷文件、DB 导出失败默认中止不生成包（没装 Immich 须
  显式 SKIP_DB_DUMP=1 并标注不完整）、agent 状态热拷贝如实标注、
  pg_dump --clean --if-exists + psql ON_ERROR_STOP=1、备份并发锁/防同秒
  覆盖/系统目录与源内递归防护；本地临时目录往返测试，真机演练未做）
- 客户使用说明 README、部署清单 deploy/（compose 编排已备：Samba 默认起、Immich 可选 profile，镜像钉版+check-env 门禁；但需客服手动部署、不是一键、未经真机验证）、Codespaces 云端 Windows 测试环境（`codespaces-windows/`）

## 待完善
1. **ESP/BCD 引导写入**：真机或虚拟机验证后启用，含失败恢复。
2. **Debian 侧 agent 回连真机验证与自动更新**：回连代码已实现（见已完成），
   待真机刷机验证首次开机下载/回连；agent 自动更新未做。
3. **服务一键部署**：Samba/Immich compose 清单已备但仍需客服手动部署（装 Docker/填 .env/拉镜像），一键部署、国内镜像与真机验证未做；APK“文件”页与音视频通话（WebRTC 信令/ICE）代码已接入，待国内 STUN/TURN 配置与真机联调验收。
4. **exe/APK 签名**：exe 无代码签名（SmartScreen/杀毒误报）；APK 的 release 签名
   CI 管道已条件化（见已完成），但签名 Secret 尚未配置、真机覆盖升级未验，
   配齐前仍是 debug 测试包，不能正式分发。Action 仍钉大版本 tag，钉完整 SHA
   需逐个核对官方仓库真实 SHA（未编造）；镜像 digest 钉版需联网实拉抄录。
5. **手机真刷开放**：结构化刷机接口接入 danger 确认（plan_id+nonce 一次性
   消费）后才开放 Magisk 修补/解锁/刷入与自动回滚；在此之前真刷未开放，
   exec 已知刷入命令模式黑名单拦截（非沙箱、不保证穷尽，禁止绕过）、
   救援只能客户电脑本地手工执行，不要对外承诺刷 root。
6. **真机验收**：Windows 小主机刷机全流程（含双系统安装与 BootNext 切换）、
   真手机刷 root 全流程、APK 真实组网与聊天联调。无测试机前不对外卖刷机功能。

## 客户流程
双击 exe / 启动 APK（自动组网）→ 配对码发客服 → 远程检测 → 红色弹窗确认清盘 →
Debian 安装（当前只到 staged，引导写入未实现；双系统只到检测分级与
BootNext 切换代码，未真机验证）→ agent 回连 → 部署 NAS → 手机 App 家庭聊天。
手机刷 root 流程当前只到检测/备份校验/dry-run 计划，真刷未开放。
