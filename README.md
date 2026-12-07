# baya — 苏州 12320 号源监控（实验版）

这是一个本机运行的 Go 监控原型：使用用户本人登录后取得的 Cookie，定时读取指定医院/医生的排班状态；检测到新出现的可预约时段时通过 QQ 邮箱提醒。程序**只读取和提醒，不自动提交挂号**。

> 当前版本不是正式版。已根据页面脚本和脱敏结构信息实现两级只读查询：先 POST `/hrs/load_doc_schedule` 读取排班 HTML，再从 `input[onclick*=loadTimeList]` 提取日期/时段/费用参数，最后 POST `/hrs/register_loadTimeList` 读取悬浮卡片 HTML。排班详情解析按页面函数 `upMessage(startTime,endTime,totalNum,num)` 的真实参数顺序处理；尚需使用不含 Cookie/个人信息的真实响应样本复核。

## 安全边界

- `config.json` 含登录 Cookie 和 QQ SMTP 授权码，已加入 `.gitignore`。不要提交、分享或上传它。
- 管理面板默认端口为 **12320**。默认仅本机访问；部署到 N1 并由 PC 从局域网访问时，设置 `allow_lan: true`、`web_addr: "0.0.0.0:12320"`，然后通过 `http://<N1局域网IP>:12320` 打开。程序只允许私有局域网来源，不接受公网地址。
- Cookie 原样保留，不将重复的 `JSESSIONID` 合并；管理面板默认只从本机访问；显式启用 `allow_lan` 后可从私有局域网访问。
- 管理面板默认拒绝非 loopback 监听地址；启用 `allow_lan` 后允许 `0.0.0.0` 或私有局域网 IP，并校验请求来源与 Origin。不要通过路由器、反向代理或内网穿透公开面板。
- 当前提供的接口地址是 **HTTP**。HTTP 不加密 Cookie；程序默认拒绝通过 HTTP 发送已配置的 Cookie。只有确认站点没有 HTTPS 接口、接受凭证明文传输风险后，才在 `config.json` 显式设置 `allow_insecure_http: true`。即便如此也不要在公共 Wi-Fi 或不可信网络运行。不要把 Cookie 粘贴到聊天窗口。
- 本程序不会保存整段 cURL，不记录 Cookie 值；导入时只把 Cookie 写入本机 `config.json`。
- 不绕过图形/短信验证码，不调用自动预约提交操作。检测结果可能滞后，必须打开官方页面复核。

## 快速开始

1. 安装 Go 1.23 或下载项目发布的对应平台二进制（目前尚未发布预编译版本）。
2. 复制 `config.example.json` 为 `config.json`，编辑 `tasks` 中的医院、科室、医生、挂号类别和费用参数。上午/下午由排班页面自动发现。当前配置使用 HTTP；如已确认网站没有 HTTPS 接口并接受 Cookie 明文传输风险，才将 `allow_insecure_http` 改为 `true`，否则不要启动监控。
3. 首次运行：

   ```sh
   go run .
   ```

   程序也会在缺少 `config.json` 时生成一个空白默认配置。
4. 默认本机模式打开 <http://127.0.0.1:12320>，在页面粘贴 `Cookie:` 请求头或 Chrome 的 `Copy as cURL`，保存后触发一次巡检。
5. 观察状态和日志；只有响应结构可识别且整轮巡检成功时，才更新号源基线。结构异常/网络错误不会被当成“无号”。

## N1 局域网部署

将配置改为：

```json
{
  "web_addr": "0.0.0.0:12320",
  "allow_lan": true
}
```

然后从同一局域网内的 PC 访问 `http://<N1局域网IP>:12320`。不要设置公网端口转发。

## 配置说明

- `allow_insecure_http`：HTTP 传输 Cookie 有被同网络观察者窃取的风险；默认 `false`。只有确认没有 HTTPS 接口并接受风险时才设为 `true`。
- `interval_min_sec` / `interval_max_sec`：两轮完整巡检之间的随机等待秒数，最小值强制为 180 秒；默认 300–420 秒。
- `request_gap_ms`：相邻接口请求的间隔，最小强制 1000 毫秒；默认 1200 毫秒。
- `days_ahead`：自动扫描今天起未来 N 天，范围 1–60。当前通过周次接口读取覆盖该日期范围的周排班；尚未提供显式日期白名单。
- `reg_type`：排班日历接口的挂号类别，页面实测示例为 `2`。
- `schedule_dept_query`：排班接口的 `deptName` 搜索字段，页面示例为空字符串；`depart_name` 用于从返回 HTML 中筛选目标科室。
- `smtp`：QQ 邮箱 SMTP_SSL 465；`auth_code` 填 QQ 邮箱生成的 SMTP 授权码，不是网页登录密码。

示例医院、科室、医生和费用参数只是占位符。请从本人浏览器的请求 Payload 中核实，不能直接假设示例值适用于你的目标医生。

## 会话失效

服务端响应正文包含“请重新登录”或“无效操作”时，程序会立即暂停后续请求并提醒更新 Cookie。你重新登录后，从 Network 中复制同域请求的 Cookie/cURL，粘贴到本机面板即可恢复。

面板展示的是“Cookie 导入后到被判定失效的观察时长”，不是服务端真实 Session 创建时间；若用户在登录一段时间后才复制 Cookie，这个值会低估 Session 的实际年龄。

## 验证

```sh
gofmt -w .
go test ./...
go vet ./...
go build ./...
```

## 当前已知限制

- 医院/科室/医生通过排班 HTML 按配置过滤；`schedule_dept_query` 是发送给接口的可选科室搜索词，留空表示不限制，`depart_name` 是本地精确过滤条件。
- 号源卡片使用 `tc_box` 和 `upMessage(startTime,endTime,totalNum,num)`；严格遵循页面逻辑：只有 `num < totalNum` 才判断有余号；`num >= totalNum` 一律按红色/不可预约处理。`num > totalNum` 可能是现场加号等造成的超计划计数，不是解析失败，也绝不会被误判为有号。
- Cookie 过期检测目前按用户提供的两段正文文本识别；仍需用真实失效响应 fixture 验证。
- Windows 的本地文件权限语义与 Unix 不同；请给 `config.json` 所在目录设置仅当前用户可读写的权限。
- 请先确认苏州 12320 网站使用规则允许这种低频只读查询；若页面明确禁止自动化访问，应停止运行。