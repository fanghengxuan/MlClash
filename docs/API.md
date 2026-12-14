# MlClash 面板 API 契约 v1

面板由一个静态前端（`cmd/mlclash-panel/web/`，被 Go `embed` 打包）和一个 Go HTTP 服务组成。
前端只与下面这些 HTTP 接口通信，**不得**直接访问 mihomo 的 9090 API（浏览器在 LAN 侧，`external-controller` 只监听 127.0.0.1）。

- 基础路径：`/api`
- 编码：请求/响应均为 `application/json`（SSE 除外）
- 时间：Unix 秒
- 出错统一返回 `{"ok":false,"error":"<可读中文原因>"}` + 合适的 HTTP 状态码
- 成功通常返回 `{"ok":true, ...}`

认证（可选）：当设置里配置了 `panelPassword` 时，除 `/api/login`、`/api/status`、`/` 静态资源外，
所有接口要求 `Cookie: mmp_token=<token>`。未登录返回 `401 {"ok":false,"error":"未登录"}`。

---

## 1. 状态

### `GET /api/status`

```json
{
  "ok": true,
  "panel": { "version": "3.2.1", "uptime": 812, "platform": "linux/arm", "dataDir": "/koolshare/mlclash" },
  "engine": {
    "running": true,
    "wanted": true,
    "autoRecover": { "attempts": 0, "lastErr": "", "nextAt": 0, "recovered": 0 },
    "autoRestart": true,
    "restartEvery": 24,
    "restartAt": "03:00",
    "lastRestartAt": 1792942000,
    "nextRestartAt": 1793028400,
    "version": "v1.19.35",
    "pid": 30211,
    "uptime": 720,
    "mode": "rule",
    "modeActual": "rule",
    "redirPort": 3333,
    "mixedPort": 7890,
    "mixedPortActual": 7890,
    "memory": 42.7,
    "fd": {
      "state": "observed",
      "open": 812,
      "softLimit": 4096,
      "hardLimit": 4096,
      "usageRatio": 0.1982421875,
      "nearLimit": false
    }
  },
  "net": { "uploadSpeed": 12543, "downloadSpeed": 861233, "upTotal": 1234567, "downTotal": 98765432, "connections": 87 },
  "iptables": { "applied": true, "lastApply": 1792942000, "blockQuic": true },
  "subs": { "count": 2, "nodeCount": 84, "lastRefresh": 1792941900 }
}
```

`engine.wanted` 表示用户期望内核运行（数据目录中的 `enabled` 标记）。`autoRecover` 记录连续失败次数、最近错误、下次重试时间和最近恢复成功时间。`restartEvery` 以小时为单位，`restartAt` 为 `HH:MM` 或空字符串。恢复和定时重启的时间戳为 `0` 时表示当前没有对应时间。

`version`、`pid`、`uptime`、`mode`、`redirPort`、`mixedPort`、`memory` 和 `fd` 只在内核运行时返回，`memory` 以 MiB 为单位。`modeActual` 和 `mixedPortActual` 在取得内核生效配置时返回。`net` 使用最近的流量和连接采样，停机时可能仍包含上一次采样值。速率以字节/秒为单位，累计流量以字节为单位。

Linux 下 `fd` 只读 `/proc/<mihomo-pid>/fd` 和 `/proc/<mihomo-pid>/limits`：`open` 是当前 FD 数，`softLimit`/`hardLimit` 是 RLIMIT_NOFILE，`usageRatio=open/softLimit`，达到 80% 时 `nearLimit=true`。平台不支持、权限不可读、PID 尚不可用或进程已退出时，`state` 分别为 `unsupported`、`unknown`、`unknown`、`exited`，并给出 `reason`；不用猜测值填充数值字段。无限限制使用 `softUnlimited`/`hardUnlimited:true` 并省略对应数值。面板不会自动修改软硬上限。

### `GET /api/settings` / `PUT /api/settings`

```json
{
  "ok": true,
  "settings": {
    "mode": "rule",              // rule | global | direct
    "allowLan": true,
    "redirPort": 3333,
    "mixedPort": 7890,
    "logLevel": "info",          // silent|error|warning|info|debug
    "autoStart": true,           // 开机自启（面板守护 + 引擎跟随启用状态）
    "blockQuic": true,           // 阻断 UDP/443 逼回 TCP
    "routerSelf": false,         // 是否也代理路由器自身流量（默认关，避免回环）
    "lanIf": "br0",              // 局域网接口
    "subInterval": 6,            // 订阅自动更新间隔（小时，0=关闭）
    "panelPasswordSet": false,   // 只读；是否已设置密码（PUT 仍用 panelPassword 字段）
    "rulePreset": "cn-direct",   // cn-direct | proxy-all
    "geoipEnable": false,        // 可选：GEOIP,CN 直连（额外下载 country.mmdb 约 7.6MB）
    "adBlock": false,            // 可选：anti-AD 优先 + category-ads-all 兜底（仅规则模式生效）
    "sniffer": true
  }
}
```

`PUT` 接受上述字段的任意子集，返回完整 `settings`。`mode` 变更会触发热重载。

---

## 2. 引擎控制

### `POST /api/engine/start` / `POST /api/engine/stop` / `POST /api/engine/restart`

```json
{ "ok": true, "message": "已启动" }
```

启动成功后需已应用 iptables 规则；失败返回 `{"ok":false,"error":"配置校验失败：..."}`。

### `POST /api/engine/reload`

重新生成配置并热重载（不中断已建立的连接）。

---

## 3. 订阅

### `GET /api/subs`

```json
{
  "ok": true,
  "subs": [
    {
      "id": "s_9f2c1a",
      "name": "机场A",
      "url": "https://example.com/api/v1/client/subscribe?token=***",
      "interval": 6,
      "enabled": true,
      "nodeCount": 42,
      "format": "clash",           // clash | base64 | uri-list | unknown
      "updatedAt": 1792941900,
      "status": "ok",              // ok | error | never
      "error": "",
      "traffic": { "upload": 10737418240, "download": 107374182400, "total": 536870912000, "expire": 1795000000 },
      "profileImportNotice": {
        "message": "仅作为节点导入，以下字段不会成为 MlClash 运行配置",
        "fields": ["rules", "proxy-groups", "dns", "sniffer"]
      }
    }
  ]
}
```

`url` 在响应里对 token 部分打码；前端编辑时通过 `GET /api/subs/{id}?reveal=1` 取原文。

Clash profile 按 mihomo file proxy-provider 的实际消费范围分类：只有顶层 `proxies` 会被 MlClash 消费；`keys`、`proxy-providers`、`payload`、`providers`、`nodes`、`servers` 和平台元数据是合法但不被消费的来源字段，已知运行字段及未来未知扩展同样不被消费。除 `proxies` 外的全部顶层字段都会进入“不会成为 MlClash 运行配置”提示，因此 `tls`、`tuic-server`、`clash-for-android`、`external-controller-*` 和未知扩展不会被隐藏，也不会因是合法来源元数据而漏报。`profileImportNotice` 会随订阅持久化并在列表、详情、新增、更新和刷新响应中出现；刷新后字段消失时旧提示会被清除。订阅仍只导入 `proxies` 语义，原 profile 文本和订阅 URL 不会被改写。

### `POST /api/subs`

Body：`{"name":"机场A","url":"https://...","interval":6}`
成功：`{"ok":true,"id":"s_9f2c1a"}`（会立即拉取一次；拉取失败仍创建并用 `status=error` 反馈）

### `PUT /api/subs/{id}`、`DELETE /api/subs/{id}`

删除后若引擎在运行则自动重载。

### `POST /api/subs/{id}/refresh`、`POST /api/subs/refresh`

重新拉取并解析；返回更新后的订阅对象 / `{"ok":true,"refreshed":2,"failed":0}`。

---

## 4. 节点与选择

### `GET /api/nodes`

由 mihomo `/proxies` 聚合而来：

```json
{
  "ok": true,
  "groups": [
    { "name": "🚀 节点选择", "type": "Selector", "now": "香港01", "nodes": [
        { "name": "香港01", "type": "Shadowsocks", "sub": "机场A", "delay": 86, "delayAt": 1792942000 },
        { "name": "日本02", "type": "Vless", "sub": "机场B", "delay": 132, "delayAt": 1792942000 }
    ]}
  ]
}
```

### `PUT /api/select`

Body：`{"group":"🚀 节点选择","node":"香港01"}`

### `GET /api/delay?name=香港01&url=http://www.gstatic.com/generate_204`

单节点测速，返回 `{"ok":true,"name":"香港01","delay":86}`；超时 `delay:0`。

### `POST /api/delay`

Body：`{"names":["香港01","日本02"],"group":"🚀 节点选择"}`
批量测速（服务端并发 ≤ 8，单节点超时 3s），返回 `{"ok":true,"results":{"香港01":86,"日本02":0}}`。

---

## 5. 规则 / 连接 / 日志

- `GET /api/rules` → `{"ok":true,"rules":[{"type":"RuleSet","payload":"cn-ip","proxy":"DIRECT"}]}`
- `GET /api/connections` → `{"ok":true,"uploadTotal":0,"downloadTotal":0,"connections":[{"id":"...","host":"www.google.com","rule":"Match","chains":["🚀 节点选择","香港01"],"upload":123,"download":456,"start":"..."}]}`
- `GET /api/logs/stream`（SSE，事件 `data: {"type":"info","payload":"..."}`）── 由服务端拉起 mihomo `/logs?level=...` 转发
- `GET /api/traffic/stream`（SSE，`data: {"up":123,"down":456}`，每秒一条）

SSE 断线由前端自动重连（EventSource 自带）。

---

## 6. 前端约定

- 纯静态：`index.html` + `css/tokens.css` + `app.css` + `js/**`（经典脚本 + `window.MM`），**不引入任何 CDN / npm 依赖**，可离线使用（路由器场景）。
- 风格参考 FlClash：四级明度表面、圆角卡片、桌面左侧栏 / 移动底部 dock、延迟只染文字（<600ms 成功 / ≥600ms 警告 / 超时错误 / 未测中性）。
- 所有文案中文；错误 toast 显示服务端 `error` 原文。
- 轮询：`/api/status` 每 10s（低端 15s，页面可见时），`/api/nodes` 每 10s，连接页 2s，日志与流量走 SSE。
- 写操作按钮需有 loading 与二次确认（删除订阅、停止引擎）。

---

## 7. 内核管理

### `GET /api/kernel`

```json
{
  "ok": true,
  "kernel": {
    "path": "/koolshare/bin/mihomo",
    "version": "Mihomo Meta v1.19.35 linux arm with go1.26.12",
    "size": 7919244,
    "sha256": "b842f4ec34bec1532971bcf48b7e24d8c4813b180cb0fd9095a472dd86b82861",
    "buildInfoSha256": "bed7e625961c53e8698744ecd6a661f5edb8c11664776515c46684f13e4780e1",
    "modTime": 1793036000,
    "backupVersion": "Mihomo Meta v1.19.35 …",
    "backupTime": 1793030000
  }
}
```

有可用备份时返回 `backupVersion` 和 `backupTime`（零值字段会省略）。

### `POST /api/kernel/upload`（multipart/form-data，字段名 `file`）

上传新的 mihomo 内核，支持两种格式：

- 原始可执行文件（linux-armv7）
- GitHub release 的 `.gz`（服务端自动解压）

服务端校验顺序（任一步失败都不会动现有内核）：

1. 大小 ≤ 96 MB
2. ELF 魔数 + 32 位 + `e_machine=40`（ARM）；UPX 压缩过的内核同样接受
3. 跑 `mihomo -v`，必须能执行
4. 用**当前配置**跑 `mihomo -t`，必须接受本插件的配置
5. 备份旧内核到 `<dataDir>/kernel/`（`mihomo.backup-*` 保留最近 1 份）
6. 替换 → 若引擎在运行则重启；**启动失败会自动回滚到旧内核**

```json
{ "ok": true, "message": "内核已更新并重启", "version": "Mihomo Meta v1.19.35 …",
  "restarted": true, "kernel": { "…": "同上" } }
```

面板在线更新只下载本项目 Release 中的固定内核及 buildinfo。两者和实际 SHA
记录在原文件同目录独立暂存、fsync、复验后提交；持久 journal 在提交前记录旧/新
摘要。启动和更新入口通过跨进程 flock 先恢复未决事务；候选启动或 API 探测失败
会恢复旧组合并重新启动、验证旧核，仍失败则保留明确的 `rollback_failed` 状态。
启动动作 skipped、错误、API 空版本或其他版本均不会计为成功；同步恢复失败时
handler 返回 500，并保留 journal、旧备份与 stage 供启动或下一次入口幂等恢复。
不再动态信任 fork 的 `slim-*` Release。

校验失败返回 400，例如：

```json
{ "ok": false, "error": "不是 32 位 ELF（当前是 64 位，请下载 linux-armv7 而不是 linux-arm64）" }
```

### `POST /api/kernel/rollback`

把当前内核与上一个备份对调（并把当前版本也存为新的备份，可来回切换），必要时重启引擎。

### `POST /api/subs/import`

手动导入配置（订阅地址在路由器上拉不动时的兜底）。Body：

```json
{ "name": "机场A", "content": "proxies:\n  - {name: HK01, type: ss, ... }" }
```

`content` 支持 Clash YAML / base64 节点列表 / 明文节点链接，上限 16 MB。
成功返回 `{"ok":true,"id":"s_xxx","sub":{…}}`；这类订阅 `url` 为空，不参与自动更新。

### `GET /api/progress`（SSE）

订阅任务进度流。添加/更新/导入订阅时推送，用来在前端展示“现在在干什么”。

```json
{ "op":"fetch", "sub":"机场A", "step":"download", "msg":"已下载 20480 字节，开始识别格式",
  "at":1793108000, "done":false, "err":false }
```

`step` 取值：`start` / `connect` / `proxy` / `retry` / `download` / `parse` / `write` / `reload` / `done` / `error`。
`done=true` 或 `err=true` 表示该任务结束。

### `GET /api/rules/set` 与 `POST /api/rules/update`

国内规则集（`GEOSITE,cn,DIRECT` 域名规则 + `RULE-SET,cn-ip,DIRECT` IP 规则）的订阅与更新；开启增强广告时同一接口也会更新 anti-AD mrs。

`GET /api/rules/set` → `{"meta":{"count":8123,"bytes":180422,"updatedAt":…,"source":…},"geosite":{"present":true,"ready":true,"downloadValidated":true,"effective":false,"restartRequired":true,"runtimeState":"restart_required","size":4354422,"updatedAt":…,"count":110177,"source":"https://…/geosite.dat"},"geoip":{…},"antiAd":{…},"auto":true,"hours":24,"preset":[…]}`

`ready`/`downloadValidated` 只表示文件存在并通过了对应校验；`effective` 表示运行中的 mihomo 已从当前文件代加载规则；`restartRequired=true` 表示文件已更新但运行内核仍使用旧缓存。`runtimeState` 为 `effective`、`restart_required`、`unknown`、`kernel_stopped` 或 `not_configured`。内核未运行时不会错误声称即时生效。

Geo/GeoIP/anti-AD 的主文件、stamp 和 meta 通过持久 journal 与提交 manifest 发布，manifest 最后写入。读取方只有在 manifest 中全部文件摘要一致时才把资源视为同一代；中断事务会在面板读取资源前恢复为完整新代或完整旧代。普通 `/configs` 热重载不能证明 mihomo 的 Geo matcher 缓存已刷新，因此不会提升 `effective` 所使用的内核启动代。

`GET /api/rules/set` 还会返回可选预设：

```json
{"preset":"chnroutes2","presets":[
  {"id":"chnroutes2","name":"chnroutes2（推荐）","note":"…","lines":"≈3900"},
  {"id":"17mon","name":"17mon china_ip_list","lines":"≈7400"},
  {"id":"loyalsoldier","name":"Loyalsoldier/geoip","lines":"≈10000"}]}
```

`POST /api/rules/update` 支持 `{"preset":"17mon"}` 或 `{"url":"…"}`（显式 url 优先）→ 下载 → 校验 CIDR → 原子替换 → 同时下载校验 `geosite.dat`（开启 `geoipEnable` 时也更新 `geoip.metadb`、开启 `adBlock` 时更新 anti-AD mrs）。不会自动重启内核，也不会把文件更新宣称成运行缓存已刷新。响应中的 `geosite` / `geoip` / `antiAd` 均带上述 `effective`、`restartRequired` 和 `runtimeState` 字段；下载失败时分别返回 `geositeError` / `geoipError` / `antiAdError`，但 IP 规则仍会成功应用。

### `GET /api/netinfo`

概览运行信息，包括当前节点及延迟、连接数、内核内存和累计流量。首次调用或缓存过期时在后台采集并返回 `{"ok":true,"pending":true}`，前端 2 秒后重试。缓存有效期为 60 秒，命中时返回 `cached: true`。`?refresh=1` 同步采集并更新缓存，响应省略 `cached`。

节点延迟优先使用内核已有的测速记录，`nodeDelayAt` 为该记录的时间字符串。有当前节点且缺少可用延迟时，由内核测速一次（5 秒超时），此时 `nodeDelayAt` 为空字符串。`nodeDelay` 以毫秒为单位，`memoryMb` 以 MiB 为单位，累计流量以字节为单位。出口比较的兼容字段 `direct`、`proxy` 固定为 `null`，`sameIp`、`proxied` 固定为 `false`。

```json
{"ok":true,"cached":true,"info":{
  "direct":null,"proxy":null,"sameIp":false,"proxied":false,
  "node":"[机场A] 日本 01","nodeDelay":88,"nodeDelayAt":"2026-11-05T10:00:00+08:00",
  "connections":12,"memoryMb":41.2,"upTotal":1234567,"downTotal":98765432,"updatedAt":1793844012}}
```

### 1.4.0 新增接口

#### `GET /api/connections`（扩展）
保留旧字段（`connections`/`uploadTotal`/`downloadTotal`），新增扁平化列表：

```json
{"ok":true,"count":2,"up":1235,"down":5680,"rows":[
  {"id":"conn-1","host":"www.google.com","dest":"142.250.1.1:443","network":"tcp","type":"Redir",
   "rule":"RuleSet","rulePayload":"cn-ip","chains":["🚀 节点选择","[机场A] 香港 01"],
   "upload":1234,"download":5678,"start":"2026-10-28T23:00:00Z"}]}
```
`host` 为空时用 `dest` 兜底；内核未运行时 `rows: []` 且带 `err`。

#### `GET /api/service`
```json
{"ok":true,"core":{"reachable":true,"version":"Mihomo Meta v1.19.35","apiLatencyMs":3},
 "iptables":{"applied":true,"lastApply":1761700000},"ports":{"redir":3333,"mixed":7890},
 "mode":"rule","modeActual":"rule"}
```
`modeActual` 直接读内核 `/configs`，用于判断设置是否真的生效。

#### `GET /api/intranet`
```json
{"ok":true,"lanIp":"192.168.50.1","iface":"br0","ipv4":["192.168.50.1"],"hostname":"TUF-AX3000"}
```
优先 `nvram get lan_ipaddr`（3 秒超时），失败回落到接口地址；取不到时仍 200 并带 `err`。

#### `GET /api/ipquality`
```json
{"ok":true,"quality":{"ip":"1.2.3.4","type":"hosting","level":"normal",
 "checks":{"proxy":false,"vpn":false,"tor":false},"source":"ipapi.is","err":""}}
```
经代理探测（api.ipapi.is → ipapi.co 回退），缓存 120 秒，`?refresh=1` 强刷；失败时 `level=unknown` + `err`，绝不 5xx。

#### 新增设置项（`PUT /api/settings`）
| 字段 | 范围/格式 | 说明 |
|---|---|---|
| `autoRestart` | bool | 定时重启开关 |
| `restartEveryHours` | 1..168 | 每 N 小时重启内核 |
| `restartAt` | `HH:MM` 或空 | 每天固定时刻重启，非法 400 |
| `autoIntervalSec` | 30..3600 | 自动选择（url-test）健康检查间隔 |
| `autoToleranceMs` | 0..1000 | 切换容差，避免节点间抖动 |

#### `GET /api/reachability`

走当前出站实测各站点可达性（并发、单目标 6 秒超时、缓存 45 秒、`?refresh=1` 强刷，永不 5xx）：

```json
{"ok":true,"updatedAt":1761700000,"targets":[
 {"id":"google","name":"Google","url":"https://www.google.com/generate_204",
  "status":"ok","httpCode":204,"latencyMs":95,"err":""},
 {"id":"chatgpt","name":"ChatGPT","url":"https://chat.openai.com/cdn-cgi/trace",
  "status":"restricted","httpCode":403,"latencyMs":210,"err":""}]}
```

`status`：`ok`（2xx）/ `restricted`（401/403/451，能连通但被限制）/ `timeout` / `fail` / `unknown`（内核未运行）。

#### `DELETE /api/connections/{id}` 与 `DELETE /api/connections`

关闭单条连接 / 全部连接。返回 `{"ok":true}` / `{"ok":true,"closed":N}`；内核未运行时 `{"ok":false,"err":"内核未运行"}`。

## 备份与恢复（1.7.0）

### GET /api/backup
导出完整备份（JSON 下载）：`kind`、`format`、`panelVersion`、`exportedAt`、`settings`、
`subs`（含订阅地址与令牌）、`providers`（订阅 id → 节点文件内容）、`rulesMeta`。

### POST /api/restore
请求体为上面的备份 JSON（≤16MB）。校验 `kind == "mlclash-backup"` 且 `format <= 1`；
设置以默认值起步再覆盖备份里出现的字段（老备份缺字段不会把 allowLan/autoStart 清成 false）；
订阅与节点文件一并写回，内核运行中会热重载。

## DNS 设置（1.7.0）

`settings` 新增：`dnsEnable`、`dnsMode`（redir-host|fake-ip）、`dnsListen`、`dnsNameserver`、
`dnsFallback`、`dnsFakeIpRange`。开启后配置里生成 `dns:` 段，fake-ip 模式自动带 `fake-ip-filter`。

## 订阅节点过滤（1.7.0）

订阅对象新增 `includeFilter` / `excludeFilter`（正则），写到 mihomo `proxy-provider` 的
`filter` / `exclude-filter`，由内核加载节点时过滤。
