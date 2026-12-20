# 家庭 NAS / 私聊小主机项目完善清单

## 已完成（2026-12-19，CI/deploy 项更新于 2026-12-20）
- tsnet 组网 + 远程执行、弹窗指令、暂停远程（配置持久化）、操作记录
- 两个独立 exe（NAS / 手机刷机）；组网令牌按用户决定先保留构建注入写死：构建时从仓库 Secret `TS_AUTHKEY` 注入 exe/APK（tag:customer + ACL 隔离，客户零输入）
- 内置家庭聊天与媒体收发（`:8765` / `:8766`）、UDP `:8767` + 子网扫描局域网发现、局域网管理员首次下发组网配置
- 硬件检测、刷机检测、备份校验、下载校验、版本号注入
- Debian 安装骨架：前置硬校验、danger 确认、preseed（预置用户/固件/目标盘）、
  kernel/initrd 下载校验；设计文档 docs/DEBIAN_INSTALL_DESIGN.md
- Debian 侧 agent 回连（代码）：`agent_url`/`agent_sha256`/`carry_over_config`
  请求字段、preseed late_command 嵌入 firstboot 脚本（下载校验 agent、
  写 systemd 服务、预置 hostname/token/tailscale.json 同名同配对码回连、
  幂等重试与 done 标记）；待真机验证，自动更新未做
- APK 已集成 `libnasagent.so`（`arm64-v8a`/`x86_64`）与 `AgentService`，提供聊天/家庭/设置/自动发现与下发界面
- platform-tools 固定版本 r37.0.1 + SHA256 校验后打包进刷机版 zip，客户不用自装 adb/fastboot
- CI check job（vet/test + tools/deploy/YAML 校验 + shellcheck 轻量检查 + check-env 强/弱密码门禁自测）、
  产物 SHA256SUMS/BUILD_INFO、TS_AUTHKEY 为空时构建直接失败；机密一律经 env 传入、
  run 脚本不做表达式插值；含机密产物仅 main push/workflow_dispatch，PR/非 main push
  只跑检查与无机密 APK 编译（不上传）；APK versionCode 取 CI 运行号递增并 aapt 核对；
  release 签名条件化（四 Secret 齐全才 assembleRelease+验签，缺失明确标注 debug，
  配一半直接失败）；客服备用工具 tools/operator.py + docs/OPERATOR_MANUAL.md
- deploy 收紧：端口默认只绑 127.0.0.1（`.env` 设 BIND_ADDR 放行局域网）、compose 内
  env-check 门禁拦弱密码（up.sh 为推荐入口）、镜像具体版本钉版 + digest 覆盖校验
  （digest 须实拉抄录，未编造）、backup.sh/restore.sh + docs/BACKUP_RESTORE.md
  （本地临时目录往返测试，真机演练未做）
- 客户使用说明 README、部署清单 deploy/（Samba/Immich 占位）、Codespaces 云端 Windows 测试环境（`codespaces-windows/`）

## 待完善
1. **ESP/BCD 引导写入**：真机或虚拟机验证后启用，含失败恢复。
2. **Debian 侧 agent 回连真机验证与自动更新**：回连代码已实现（见已完成），
   待真机刷机验证首次开机下载/回连；agent 自动更新未做。
3. **服务一键部署**：Samba/Immich 正式编排与国内镜像；APK“文件”页与音视频通话（WebRTC 信令）接入真实服务端。
4. **exe/APK 签名**：exe 无代码签名（SmartScreen/杀毒误报）；APK 的 release 签名
   CI 管道已条件化（见已完成），但签名 Secret 尚未配置、真机覆盖升级未验，
   配齐前仍是 debug 测试包，不能正式分发。Action 仍钉大版本 tag，钉完整 SHA
   需逐个核对官方仓库真实 SHA（未编造）；镜像 digest 钉版需联网实拉抄录。
5. **真机验收**：Windows 小主机刷机全流程、真手机刷 root 全流程、APK 真实组网与聊天联调。
   无测试机前不对外卖刷机功能。

## 客户流程
双击 exe / 启动 APK（自动组网）→ 配对码发客服 → 远程检测 → 红色弹窗确认清盘 →
Debian 安装（当前只到 staged，引导写入未实现）→ agent 回连 → 部署 NAS → 手机 App 家庭聊天。
