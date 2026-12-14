# 开发与构建

## 环境

- Go 1.23（`go.mod` 与 CI 均使用 1.23）
- `sh`、`curl`、`tar`、`gzip`
- `python3`（前端静态检查）
- 不需要 Node.js：前端是原生 HTML/CSS/JS，通过 `go:embed` 打进面板

## 构建

```sh
./build.sh                        # armv7 koolshare 安装包
./build.sh --no-download          # 只用 .cache 里的内核与规则
./build.sh --dev                  # 额外编译本机可运行的 panel，便于调试
./build.sh --kernel /path/mihomo  # 使用指定的内核文件
PANEL_UPX=1 ./build.sh            # 面板二进制用 UPX 压缩
NOKERNEL=1 ./build.sh             # 不打包内核
./tools/build-merlin-package.sh   # Merlin 原生安装包
```

产物在 `dist/`，同时生成 `.sha256` 校验文件。`build.sh` 会先运行 `python3 tests/ui_check.py`，检查不通过时停止打包。

## 测试

```sh
go vet ./...
go test ./...
python3 tests/ui_check.py
sh tests/merlin_install_smoke.sh
sh tests/install_smoke.sh         # 需要先构建 dist/stage
sh tests/e2e.sh                   # 需要本机可运行的 mihomo 内核
```

`.github/workflows/ci.yml` 执行 `go vet`、armv7 交叉编译、前端静态检查、Merlin 安装冒烟与 `go test`。`tests/e2e.sh` 依赖脚本内设定的本机内核路径，按需调整。

## 项目结构

```
cmd/mlclash-panel/   Go 面板与内嵌前端（web/）
plugin/              两种固件的安装/卸载脚本、控制脚本、版本号
tools/               可复现内核构建、校验与 Merlin 打包脚本
tests/               单元、冒烟与端到端测试
docs/                安装、FAQ、API、内核与开发文档
```

## 版本号

同一个版本号需要同步四处：

- `cmd/mlclash-panel/main.go` 的 `panelVersion`
- `plugin/version`
- `plugin/webs/Module_mlclash.asp` 的 `PKG_VERSION`
- `cmd/mlclash-panel/web/index.html` 的资源版本号（用于打破浏览器缓存）

## 内核

内核供应链固定值集中在 `plugin/scripts/kernel_manifest.sh`：
MetaCubeX/mihomo `v1.19.35` / `af0c8cd6`、Go 1.26.12、UPX 5.3.1，
以及 ARMv7 tags、制品大小和 SHA-256。`build.sh`、Merlin 打包、Release
工作流和安装器都使用该清单。

```sh
./tools/build-kernel-official.sh --rebuild  # 空环境、双临时工具链构建并验证
./tools/build-kernel-official.sh --verify   # 只校验缓存制品
sh tests/kernel_build_test.sh               # 负向供应链门槛
```

默认构建不再下载 `fanghengxuan/mihomo` 的动态 `slim-*` Release。
内核体积、公开制品、候选摘要与真机回滚见 [kernel.md](kernel.md)。

构建脚本每次从固定 SHA 的 Go/UPX 归档解压到本轮独占临时目录，并二次解压比较
整树；`pkg/tool` 编译器被篡改会拒绝。两次构建分别使用全新
临时 `GOPATH/GOMODCACHE/GOCACHE`，`env -i` 清空外部 `GOFLAGS/CC/LDFLAGS`。
可选的 `MLCLASH_GO_ARCHIVE` / `MLCLASH_UPX_ARCHIVE` 只提供归档缓存路径，
每次仍校验归档 SHA 并重新解压，不执行缓存中已解压的程序。

面板内核事务在 `dataDir/kernel-txn` 保存旧组合和 journal，以跨进程 flock 串行化。
启动、在线更新、上传和回滚入口都会先恢复未决事务；回滚后必须通过旧核控制 API
版本/可达性探测，失败则保留 `rollback_failed` 状态。候选/旧核必须返回
`actionCompleted`，版本 token 精确匹配才算成功；同步恢复失败必须保留证据，不能
清理 txn 或让面板继续提交。`preservePending` 同时保护 kernel/buildinfo/SHA
三类 stage；无旧核的首次安装回滚还要求删除检查、目录 fsync 和不残留复验全部通过。

3.2.1 发布只能创建新 tag：`tools/check-release-tag.sh` 对已存在 tag 或无法确认
HTTP 404 的查询一律失败，Release 上传不带 `--clobber`。
