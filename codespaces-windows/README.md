# 用 GitHub Codespaces 免费云电脑测试 exe

没有 Windows 电脑时，用 GitHub Codespaces（免费额度）开一台云端 Windows 10，
在浏览器里操作桌面，双击测试本仓库构建出的 exe（如 `family-nas-agent.exe`、
`phone-root-agent.exe`）。

配置：Windows 10、2 核、4GB 内存、32GB 硬盘（见 `docker-compose.yml`）。

## 步骤

### 1. 开 Codespace（选 4 核）

1. 打开仓库主页，点绿色 **Code** 按钮 → **Codespaces** 标签。
2. 点 `...` → **New with options...**（不要直接点默认创建，默认是 2 核，跑 Windows 会很卡）。
3. Machine type 选 **4-core**（16GB 内存那档），其余默认，点 **Create codespace**。
4. 等它建好进入 VS Code 网页界面（首次要拉 devcontainer 镜像，几分钟）。

### 2. 启动 Windows

在 Codespace 底部终端整段复制粘贴运行：

```bash
cd codespaces-windows && docker compose up -d && docker compose logs -f
```

- 首次启动会下载 Windows 10 镜像并自动安装，大约十几分钟，日志里能看到进度。
- 看到类似 `Windows started successfully` 或安装完成提示后，按 `Ctrl+C` 退出看日志（容器还在后台跑）。
- 以后再启动不用重装，直接 `docker compose up -d` 就能开机。

### 3. 打开 Windows 桌面

1. 在 VS Code 底部面板点 **PORTS**（端口）标签。
2. 找到 **8006** 端口，点它那行的地球图标，在浏览器新标签打开网页桌面。
3. 等 Windows 进桌面。默认账号一般会自动登录；若要输密码，默认用户 `Docker`、密码 `admin`。

> ⚠️ 8006 网页桌面没有密码保护，端口可见性务必保持 **Private**（默认就是），
> 不要改成 Public，否则任何人拿到链接都能操作这台 Windows。

### 4. 把 exe 放进共享目录测试

1. 去仓库 **Actions** → 最新一次成功构建 → 下载产物 `agent-binaries`，解压拿到 exe。
2. 在 Codespace 左侧文件树打开 `codespaces-windows/shared/` 文件夹，
   把 exe 拖进去（或右键 Upload 上传）。
3. 回到 Windows 网页桌面，桌面上有 **Shared** 文件夹（也是 `Z:` 盘），
   打开就能看到刚放的 exe，双击运行测试。
4. SmartScreen 弹“Windows 已保护你的电脑”时，点“更多信息”→“仍要运行”（未签名程序正常现象）。

测试完关机：在终端运行 `cd codespaces-windows && docker compose down`，
或直接在 Windows 里关机。系统盘数据在 `codespaces-windows/storage/`，
下次开机还在；删掉该目录等于重装系统。

## 注意事项

- **免费额度**：个人免费账号每月 120 核时。4 核机器开 1 小时扣 4 核时，
  约等于每月能开 30 小时。额度用完且没绑支付方式时 Codespaces 会停用，
  不会扣费；下个月额度刷新。
- **闲置停机**：Codespace 默认闲置 30 分钟自动停机（可在 GitHub 设置里改，
  最长 4 小时）。停机后重新打开 Codespace，再运行 `docker compose up -d` 即可，
  Windows 数据不丢（除非删掉 Codespace 本身）。
- **用完记得停**：测完在仓库 Codespaces 列表里 Stop 掉，别让它空转烧额度。
  长期不用就 Delete，释放存储额度。
- **性能**：这是虚拟机套虚拟机，操作有延迟，只适合验证 exe 能否双击启动、
  组网、弹窗、界面显示等功能，不适合测性能。刷机 exe 的 adb/fastboot
  需要真手机插 USB，云电脑里测不了那部分。
- **KVM**：配置里映射了 `/dev/kvm` 做硬件加速。若 `docker compose up` 报
  `/dev/kvm` 不存在，先在终端运行 `ls -l /dev/kvm` 确认；没有的话删掉
  `docker-compose.yml` 里 `/dev/kvm` 那一行再启动，会变成纯模拟运行，非常慢，
  只够勉强验证能不能开机。
- **RDP（可选）**：3389 端口已转发，想用远程桌面客户端连的话，
  在 PORTS 面板复制 3389 的转发地址连接，体验比网页桌面流畅。
