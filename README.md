# baya v1.0.3 — 苏州 12320 号源雷达

Go 编写的 12320 排班查询和邮件提醒工具。程序版本统一使用语义版本号（当前 **1.0.3**），网页右上角显示版本，并可从“设置”中检查和安装更新。

## 面板

运行程序后打开 http://<运行设备IP>:12320。

- **排班查询**：填写医院、科室、医生，点击立即巡检，显示所有查到的时段，包括已满时段。
- **Cookie**：粘贴 Cookie 请求头或 Chrome Copy as cURL，凭证仅保存在本机配置。
- **邮件**：配置 QQ 邮箱和 SMTP 授权码；手动巡检发送完整报告，自动巡检仅提醒新开放时段。
- **巡检频次**：默认白天随机 5–7 分钟；夜间默认以 15 分钟为基准，随机浮动 ±2.5 分钟（实际 12.5–17.5 分钟）。设置中可选择不随机、±1、±2.5、±5 或 ±10 分钟。
- **设置 → 检查更新**：查询 GitHub 最新语义版本；发现新版本后下载当前平台程序、核对 SHA256SUMS.txt、校验系统/CPU 架构、备份并替换后重启。下载优先使用 Go HTTPS 客户端，遇到 TLS/网络兼容问题时会回退到系统 curl（仍验证 HTTPS 和 SHA256）；更新页会等待重启后自动刷新，失败原因会留在面板日志和提示中。
- **设置 → 上传更新**：上传从 GitHub Release 下载的当前设备程序文件。N1 使用 baya-linux-arm64；Windows x64 使用 baya-windows-amd64.exe。程序会检查文件格式和架构，不接受错误平台的文件。

自动更新需要程序目录有写权限。Linux 服务模式下会退出当前进程，由 procd、Supervisor 或 systemd 自动拉起；手动运行时会尝试启动重启辅助进程。Windows 会在主程序退出后由 PowerShell 替换文件并重启。更新前的程序备份为可执行文件旁的 .previous 文件。

## N1 一键安装

在 N1 (aarch64 / ARM64) 上以 root 执行：

curl -fsSL https://github.com/xiaobei206/baya/releases/latest/download/install-n1.sh -o /tmp/baya-install-n1.sh
sh /tmp/baya-install-n1.sh

安装脚本会下载最新 Linux ARM64 二进制、验证 SHA256，并配置 Supervisor、iStoreOS/OpenWrt procd 或 systemd 开机守护。重复执行不会覆盖已有配置。

安装后从 PC 打开 http://<N1局域网IP>:12320。

## 发布与测试

程序版本在 update.go 的 appVersion 常量中统一维护。GitHub Actions 按 v1.0.2 这样的语义版本命名 Release，构建 Windows x64 和 Linux ARM64 文件，并生成 SHA256 校验清单。当前 GitHub Actions 若不允许创建新 Release，会更新现有 Release 的资产作为兼容回退；要创建全新版本 Release，可在仓库 Actions Secrets 中添加有 Release 创建权限的 BAYA_RELEASE_TOKEN。

本地检查：gofmt -w .、go test -race ./...、go vet ./...、go build ./...

## 网络与安全

12320 当前接口使用 HTTP，Cookie 传输不加密。面板监听所有网卡且没有登录认证，请仅在可信的家庭/办公网络使用，不要映射到公网。本程序只读排班并提醒，不会自动挂号。


## v1.0.1

- 夜间默认巡检间隔调整为 15 分钟，白天仍为 5–7 分钟。
- 首次升级旧配置时，将原先默认的 60 分钟夜间间隔迁移为 15 分钟，并写回配置；用户设置的其他间隔保留。
- 面板、Cookie 更新时间和运行日志统一按 Asia/Shanghai 显示，避免依赖 N1 的 `time.Local`。


## v1.0.2

- 夜间间隔增加可选随机浮动范围，默认 15 分钟基准 ±2.5 分钟。
- 原有 v1.0.1 配置自动迁移到配置版本 2，夜间间隔、Cookie、任务和邮件配置保留。
- 在线更新增加 curl 兼容回退与等待页自动刷新，更新失败时保留清楚的错误信息。


## v1.0.3

- 单个排班的号源明细响应无法识别时，隔离并跳过该时段，继续查询其他日期和时段。
- 在面板日志和手动巡检邮件中保留服务器原始响应（超长内容会截断），方便人工判断网站新增的业务状态。
- 部分巡检明确标记为未核实，不把未知响应当成无号；会话失效仍然中止本轮。
