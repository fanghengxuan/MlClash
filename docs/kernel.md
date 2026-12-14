# 内核档案与 3.2.1 供应链

本文件区分已核验的公开 MlClash 制品与本次 3.2.1 候选供应链，不把历史手工内核、
源码标签或候选摘要写成已经在真机运行的事实。

## 公开 v3.0.0/v3.2.0 实际制品

| 项目 | 值 |
| --- | --- |
| 公开安装包 | MlClash `v3.0.0`、`v3.2.0` 的 Merlin ARMv7 包 |
| 安装后文件 | `/jffs/mlclash/bin/mihomo` |
| 版本基线 | mihomo `v1.19.33`，`slim-v1.19.33` |
| 压缩文件 | UPX 后的文件，**7,870,336 字节** |
| 压缩文件 SHA-256 | `d9299808068b0a7db7c29a5ea3a9899d077ec9d881dc4eed2de1dad9930b910f` |
| UPX 解包大小 | **34,799,742 字节** |
| 解包文件 SHA-256 | `32e23fbc2cccaa496e997a70570c58c59662d7c076176115689b12ea845a035d` |
| mihomo 源码提交 | `96dcbc60ab213b3442af19b6cbd394dd706a29ae` |
| 构建时间 | `2026-10-29T06:04:59Z` |
| 工作树状态 | `vcs.modified=false` |
| 工具链与目标 | `go1.26.10`，`GOOS=linux`，`GOARCH=arm`，`GOARM=7`，`CGO_ENABLED=0` |
| 构建标签 | `with_low_memory,no_fake_tcp,no_tailscale,no_easytier,no_zerotier` |

设备实际执行的是 `/jffs/mlclash/bin/mihomo`（UPX 压缩文件）。复核时解包到
`/tmp/mlclash-mihomo`，该展开文件只用于 SHA、ELF 和 Go build info 检查。

`96dcbc60` 是 fanghengxuan/mihomo 的 `slim-v1.19.33` 标签和 slim 分支提交。
相对共同父提交 `v1.19.33`，该 fork 只增加 slim 构建脚本、CI 和文档，没有修改 Go 源码。
`96396ba` 是同为 `v1.19.33` 子提交的另一条构建记录，不是公开 v3.0.0/v3.2.0 包内制品的修订号。

## 与官方发布的差异

官方 `mihomo-linux-armv7-v1.19.33` 使用 `with_gvisor`、不压缩，未压缩文件为
56,230,014 字节。公开 MlClash 包使用上述 slim 标签并经过 UPX 压缩：

- 去掉 gVisor 和三个组网模块，并启用低内存缓冲。这与本项目默认的 Linux
  `redir-port` + iptables 路径没有直接依赖冲突。
- 内核仍保留代理 provider、规则集、透明代理、sniffer 和 REST 控制所需功能。
- UPX 会增加启动自解压的内存峰值和时间；它是制品属性，不能从提交号推断运行表现。

## 复核方法

不要用源码标签、文件名或二进制字符串猜测构建修订号。对实际下载的公开包执行：

```sh
upx -d -o /tmp/mlclash-mihomo /jffs/mlclash/bin/mihomo
sha256sum /jffs/mlclash/bin/mihomo /tmp/mlclash-mihomo
go version -m /tmp/mlclash-mihomo
```

核对 `vcs.revision=96dcbc60ab213b3442af19b6cbd394dd706a29ae`、
`vcs.modified=false`、工具链、`GOARM`、构建标签和两个 SHA-256。
本文档记录的是公开 v3.0.0/v3.2.0 包核验结果；后续发布包必须重新解析其自身构建信息。

## 设备只读检查

```sh
/jffs/mlclash/bin/mihomo -v
free
pid=$(pidof mihomo)
cat /proc/$pid/status | grep -E "VmRSS|VmSize"
cat /proc/$pid/limits | grep "Max open files"
find /proc/$pid/fd -mindepth 1 -maxdepth 1 | wc -l
```

这里只读检查版本、内存、RLIMIT 和 FD 当前数；面板不会自动提高系统上限。
Merlin 包括 3.2.1 都安装和执行 `/jffs/mlclash/bin/mihomo`；Koolshare 使用
`/koolshare/bin/mihomo`。排障时应以 `GET /api/kernel` 返回的实际路径为准。

如果 `VmSize` 明显超过 100 MB、或者 8 小时运行后 `MemAvailable` 低于 20 MB，
应使用面板内核回滚或重新安装已校验的公开 v3.2.0 包，不应临时换成未校验二进制。

## 3.2.1 固定内核：官方 v1.19.35

3.2.1 代码和本地候选包固定构建 MetaCubeX 官方 v1.19.35。下表的无 UPX 文件是
构建与反向解压校验的中间制品，不直接装入路由器。

| 项目 | 值 |
| --- | --- |
| 源码 | [MetaCubeX/mihomo v1.19.35](https://github.com/MetaCubeX/mihomo/tree/v1.19.35) |
| 提交 | `af0c8cd6fe314e01cad8bb6bfbe3df717262a1a0` |
| 工具链 | Go 1.26.12（`go.dev/dl` 官方包，SHA-256 `8b4ad658d0e26c675a8ea1577dd19720e0abaa71d1b74745fb780e271889674d`） |
| 目标 | `CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7` |
| Tags | `with_low_memory,no_fake_tcp,no_tailscale,no_easytier,no_zerotier` |
| 制品名 | `mihomo-linux-armv7-v1.19.35-af0c8cd6-go1.26.12`（无 UPX） |
| SHA-256 | `a169061cb75509126fb7aa3490b5210fedc76bd788ff4f9aa8ff85c71beca78f` |
| 大小 | 34,996,350 字节（约 34.18 MiB，未 UPX） |

可审计构建入口：

```sh
./tools/build-kernel-official.sh --rebuild
./tools/build-kernel-official.sh --verify
```

脚本每次从 MetaCubeX 官方仓库取得固定 commit，独立构建两次并用 Go 1.26.12
检查 buildinfo，再分别 UPX、反向解压两次。固定时间与空 build-id 使同一输入的
无 UPX、UPX 和 buildinfo 摘要可复现。QEMU ARMv7 无网卡环境中，版本输出、合成配置
校验、Sniffer skipList 回归、TFO 回环测试及 mixed-port 本地回环请求均通过。

**JFFS 结论：不适合作为现有包的常驻内核。** 未压缩内核本身已约 34.18 MiB，
高于项目声明的 18 MiB 总可用空间门槛；相比当前 UPX 内核增加约 25.8 MiB。
只有在该候选为临时/功能基准，并能取得真机实际 `df -k /jffs` 余量后才可进一步评估。

### UPX 5.3.1 打包目标

从上述无 UPX 制品生成，不重新构建源码：

```sh
upx --best --lzma mihomo-linux-armv7-v1.19.35-official-slim-upx
```

| 项目 | 值 |
| --- | --- |
| UPX | 5.3.1；官方源码 SHA-256 `ece4a0cbbe9b6584de2e39d0d887b3ecdfd1648d5ad8e20266485a76de09c28a` |
| 压缩前 | 34,996,350 字节；SHA-256 `a169061cb75509126fb7aa3490b5210fedc76bd788ff4f9aa8ff85c71beca78f` |
| 压缩后 | 7,919,244 字节（22.63%）；SHA-256 `b842f4ec34bec1532971bcf48b7e24d8c4813b180cb0fd9095a472dd86b82861` |
| `upx -t` | 通过 |
| 反向解压 | 34,996,350 字节，SHA-256 与压缩前完全一致 |

QEMU Cortex-A7、无网卡、仅回环环境中，UPX 自解压后的 `mihomo -v`、合成配置
`mihomo -t`、Sniffer skipList 定向测试、REST controller 和 mixed-port 本地回环
均通过。与公开已装 v3.2.0 内核的 **7,870,336 字节**相比，候选 **多 48,908 字节**；
它仍在同一安装体积量级，但不能表述为“更小”。

UPX 每次 exec 都要把约 34.18 MiB 镜像自解压。QEMU 同一来宾的采样中，候选就绪后
VmRSS 为 31,296 KiB，无 UPX 为 22,780 KiB，多约 8,516 KiB；启动轮询也明显更慢。
因此 256 MiB 或内存紧张设备仍存在峰值内存、启动慢和 OOM 风险。

**结论：** 3.2.1 打包和在线更新使用上述固定 UPX 内核，构建器、安装器和面板都
核验同一组摘要及 buildinfo。本次只生成并核验候选包，没有部署到路由器或发布；
本机仍未取得真机实时 JFFS 余量、Cortex-A7 启动时间或完整业务回归。真机 canary
失败时应通过面板回滚或恢复公开 v3.2.0 已校验包。

### 3.2.1 发布链加固

- 新发布使用 `3.2.1`，不会覆盖公开的 `v3.2.0` tag 或资产；Release 在 tag 已存在、
  或无法确认 HTTP 404 时失败，并且不再使用 `--clobber`。
- Go/UPX 不复用可写工具缓存，也不从系统 PATH 选取工具。每次只从固定 SHA 的
  官方 Go 归档和 UPX 归档（Linux release / Darwin Homebrew bottle）解压到本轮
  独占临时目录；Go 会再次解压并比较整棵目录（含 `pkg/tool` 全部编译器），UPX
  也会二次解压比较。篡改 `pkg/tool` 任一可执行文件会中止构建。
- 两次构建各用全新临时 `GOPATH`、`GOMODCACHE`、`GOCACHE`，通过 `env -i` 固定
  `GOENV=off`、`GOWORK=off`、`GOTOOLCHAIN=local`、`GOPROXY` 和 `GOSUMDB`，
  清除调用者的 `GOFLAGS/CC/LDFLAGS` 等值。故意污染这些变量的双次构建仍复现
  `a169061c…` 与 `b842f4ec…`。
- 面板在线更新用持久 journal 记录旧/新摘要，把 kernel、buildinfo 和实际 SHA
  记录在原文件同目录完整 stage、fsync、复验，再提交。journal 和旧组合备份位于
  数据目录根下，不随 `/tmp` 内核备份软链丢失。
- 启动和每个更新/回滚入口先用跨进程 `flock` 取得独占锁并恢复未决事务；重复
  恢复是幂等的。提交中断、掉电遗留或候选启动/控制 API 探测失败都会恢复同一旧
  组合，并实际重新启动、探测旧核版本与可达性。旧核也失败时会再恢复/重试一次，
  仍失败则持久保留 `rollback_failed` 状态，避免只恢复文件却静默停机。
- 候选与旧核重启只接受 `actionCompleted`；`actionSkipped`（即使错误为 nil）、
  启动错误、API 错误/空版本或其他版本全部按失败处理。版本从完整 build label
  解析为独立 token 后精确比较 `v1.19.35`，不再使用反向子串或包含判断。
- 同步半提交后的恢复若失败，不会删除 journal/txn：阶段置为
  `rollback_failed`，旧备份与未消费 stage 保留，handler 返回明确 500；只有旧
  kernel/buildinfo 恢复、fsync、最终校验都成功后才写 rolled_back 并清理事务。
  kernel、buildinfo 和 SHA 记录的 stage 使用同一 `preservePending` 清理门；
  目的目录完全可写时恢复失败也必须保留所有尚未消费的 stage，而非依赖权限错误。
- 首次安装没有旧核时，回滚必须逐项删除 kernel、buildinfo 和实际 SHA 记录，
  检查每次删除、fsync 目录并用 `lstat` 复验三项都不存在。任何删除失败或残留都
  保留 `rollback_failed` journal/未消费 stage 并返回错误，不能把首次安装失败
  伪装成清理成功。
- 安装器把固定期望摘要直接内嵌在可信脚本中，不读取安装包内可写的
  `kernel_manifest.sh`。修改包内 manifest 无法改变安装器的校验值。
- 安装器把源文件复制到目的目录独立 stage 后重新验证固定大小/SHA/buildinfo，
  再 rename，安装完成后复验最终文件，并写入 `mihomo.sha256` 实际摘要记录。
- 面板的 Geo/GeoIP/anti-AD journal、跨进程恢复锁和持久 manifest 与内核组合事务
  各自封闭。内核提交仍独立保护 kernel/buildinfo/实际 SHA 记录；普通配置热重载
  不会把更新过的 Geo 文件误报成已经由运行内核加载，新的内核启动才捕获新 manifest。
- `syncDirectory` 合并为一条共享实现：报告目录同步与关闭错误，同时保留对不支持
  目录 `fsync` 的平台错误兼容，A 的原子文件路径和 B 的内核 journal 使用同一实现。

### 固件 SHA-256 兼容性

真机已确认 TUF-AX3000 / gnuton 388.11_1 没有 `sha256sum` 命令，因此安装器不再
假定该命令存在。它依次探测并实际调用：

1. 独立 `sha256sum`
2. 固件 `openssl dgst -sha256`
3. BusyBox `sha256sum` applet（先通过 `busybox --list` 确认存在）
4. 独立 `shasum -a 256`

返回值必须是 64 位十六进制摘要。以上全部不可用或输出无效时，安装器在停止和写入
之前拒绝安装，绝不降级为 md5 或跳过校验。面板的 SHA-256 计算使用 Go 内置
`crypto/sha256`，不依赖固件命令。TUF-AX3000/gnuton 388.11_1 真机已确认可直接
调用 `/usr/sbin/openssl`；没有可用实现时安装包仍必须失败关闭。

### BusyBox 缺少 command 内建时的运行时探测

TUF-AX3000/gnuton 388.11_1 的 `/bin/sh` 是 BusyBox 1.25.1，实际没有 `command`
内建；对 `command -v openssl` 的探测可能以 127 失败，即使 `openssl` 本身可用。
固件侧的安装、setup、manifest、ctl 和卸载脚本因此不再使用 `command -v`。
共享的 `scripts/runtime_paths.sh` 先检查登记的绝对路径，再用 `IFS=:` 遍历 PATH
的绝对目录，并用 `[ -f ] && [ -x ]` 验证普通可执行文件。

实测存在 `/usr/sbin/openssl`、`/bin/busybox`、`/usr/sbin/iptables` 和
`/usr/sbin/ip6tables`、`/usr/bin/nohup`、`/usr/sbin/curl`、`/usr/sbin/wget`；
`sha256sum`、`shasum`、dbus 和 BusyBox `sha256sum` applet 均缺失。摘要探针先试
`sha256sum`，再调用可用的 openssl，随后只接受确实列在 BusyBox applet 清单中的
`sha256sum` 和 shasum；每次输出都要经过严格 64 位十六进制校验，全不可用或输出
无效时拒绝安装。ctl 与卸载脚本使用同一探针定位清理工具，但 iptables/ip6tables
的链名、表名、精确规则和 POST 目标不变。构建侧工具仍可使用宿主 `command -v`。
