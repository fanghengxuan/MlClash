# 更新记录

## 3.2.2

- 概览显示当前节点的质量等级，后台探测支持备用查询源。
- 主组和自动选择排除已标记风险的节点，订阅子组保留手动选择。
- 启用面板密码后收敛匿名状态接口，并修复使用外部内核的打包流程。

## 3.2.1（2026-12-14）

- 内核构建、安装与在线更新固定到 MetaCubeX/mihomo v1.19.35，并校验固定 SHA、buildinfo 和工具链二进制摘要。
- kernel 与 buildinfo 成对暂存、提交、复验和回滚，失败不会留下不匹配组合。
- 发布流程使用 3.2.1 新 tag，拒绝覆盖已有版本或资产。

## 3.2.0（2026-11-05）

- **节点出口 IP 质量展示**：订阅更新完成后，面板在后台逐个探测节点的出口 IP，
  节点页每个节点显示「良好 / 一般 / 有风险 / 未测」，悬停可看类型与说明；
  结果持久化到数据目录，不阻塞面板
- **自动选择排除风险节点**：「♻️ 自动选择」动态生成 `exclude-filter`，把被公开库
  标记为代理/VPN/Tor 的节点排除，组内仍由内核按延迟选择；全部节点都有风险时保留全部，
  避免组为空
- 探测使用独立的本地 mixed 监听端口和隐藏策略组，只影响探测流量，不干扰主选择
- 修复 `exclude-filter` 未锚定导致的子串误排除（例如 `[机场A] 加拿大` 会误伤
  `[机场A] 加拿大 IPv6`）
- 真机验证（TUF-AX3000）：77 个节点中 26 个 risky 节点被自动选择排除，组内 risky 为 0；
  节点页质量标签正常，国内直连与代理行为不受影响

## 3.1.2（2026-11-04）

- **代码布局重构**：53 个 `.go` 文件与 `web/` 移入 `cmd/mlclash-panel/`，根目录只保留构建脚本、安装器、工具、测试和文档
- 同步更新 `build.sh`、Merlin 打包脚本、CI、`tests/ui_check.py`、图标生成器与文档路径
- 无功能/行为变更；`go test -race`、前端检查、安装冒烟与两包构建均通过

## 3.1.1（2026-11-03）

- **修复 IPv6 流量完全绕过透明代理**：此前只给 IPv4 加了 REDIRECT，手机走 IPv6 时
  广告拦截和代理都不生效
- 新增 `ip6tables` nat 链 `MLCLASH6` / `MLCLASH6_OUT`：绕过 `::1`、`fc00::/7`、
  `fe80::/10`、`ff00::/8` 和本机 LAN /64，其余 TCP REDIRECT 到 redir 端口
- IPv6 QUIC（UDP/443）REJECT，迫使回落 TCP；IPv6 TCP MSS 钳制
- 引擎启停、`ctl.sh` 与 koolshare/Merlin 卸载脚本同步清理 IPv6 规则
- 真机验证：IPv6 下 `gdt.qq.com` / `doubleclick.net` / `pangle.cn` REJECT，
  baidu / example / Google 正常；IPv4 行为不变

## 3.1.0（2026-11-03）

- **去广告合并为单一开关**：优先使用 anti-AD `mihomo.mrs`（约 10 万条域名，约 0.85MB），
  并保留内置 `category-ads-all` 兜底/补漏；关闭时两条规则一起移除
- anti-AD 列表跟随 `ruleAutoUpdate` / `ruleIntervalH` 自动更新（默认 24h），
  也支持规则页「立即更新」；官方源失败自动回退 raw / jsDelivr
- 规则页显示 anti-AD 列表状态（大小、更新时间）；默认关闭，避免 10 万条列表误杀
- 国内直连新增 `GEOSITE,apple-cn,DIRECT` / `GEOSITE,google-cn,DIRECT`（零额外下载）
- 修复设置页异步加载竞态：设置后到齐时控件可能仍显示旧值，保存时会把旧值写回
- 真机验证：anti-AD 852.5KB，`gdt.qq.com`/`pangle.cn`/`doubleclick.net` REJECT，
  baidu/bilibili/Google 正常；引擎内存约 62MB，jffs 可用 23.7MB

## 3.0.0（2026-11-02）

首个公开版本。

- 原生安装：Asuswrt-Merlin/gnuton（`/jffs/mlclash`）与 koolshare/SWRT（`/koolshare/mlclash`）
- mihomo slim armv7 内核 + Go 面板（内嵌 Web，无需 Node.js 构建）
- 订阅管理、节点分组/测速、rule / global / direct 模式
- IPv4 透明代理（iptables REDIRECT）、QUIC 阻断、国内直连（GEOSITE cn、可选 GEOIP、cn-ip CIDR）
- 可选去广告、可选 DNS（redir-host / fake-ip）
- 备份恢复、存储清理、内核上传/在线更新/回滚
- 开机自启、定时重启、面板密码、日志级别
