# 家庭 NAS / 私聊小主机项目完善清单

## 已完成（2026-12-18）
- tsnet 组网 + 远程执行、弹窗指令、暂停远程、操作记录
- 两个独立 exe（NAS / 手机刷机），Secrets 注入密钥双击自动组网
- 硬件检测、刷机检测、备份校验、下载校验、版本号注入
- Debian 安装骨架：前置硬校验、danger 确认、preseed（预置用户/固件/目标盘）、
  kernel/initrd 下载校验；设计文档 docs/DEBIAN_INSTALL_DESIGN.md
- Debian 侧 agent 回连（代码）：`agent_url`/`agent_sha256`/`carry_over_config`
  请求字段、preseed late_command 嵌入 firstboot 脚本（下载校验 agent、
  写 systemd 服务、预置 hostname/token/tailscale.json 同名同配对码回连、
  幂等重试与 done 标记）；待真机验证，自动更新未做
- platform-tools 打包进刷机版 zip，客户不用自装 adb/fastboot
- 客户使用说明 README、部署清单 deploy/（Samba/Immich 占位）

## 待完善
1. **ESP/BCD 引导写入**：真机或虚拟机验证后启用，含失败恢复。
2. **Debian 侧 agent 回连真机验证与自动更新**：回连代码已实现（见已完成），
   待真机刷机验证首次开机下载/回连；agent 自动更新未做。
3. **服务一键部署**：Samba/Immich/私聊服务端正式编排与国内镜像。
4. **APK 集成**：当前安卓端以 Termux 二进制为主，APK 壳未集成。
5. **exe 签名**：防 SmartScreen/杀毒误报。
6. **真机验收**：Windows 小主机刷机全流程、真手机刷 root 全流程。
   无测试机前不对外卖刷机功能。

## 客户流程
双击 exe → 配对码发客服 → 远程检测 → 红色弹窗确认清盘 →
自动刷 Debian → agent 回连 → 部署 NAS+聊天 → 手机 App 登录。
