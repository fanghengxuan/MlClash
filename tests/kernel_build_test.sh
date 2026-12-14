#!/bin/sh
# 供应链负向测试：不访问网络，不依赖 ARM；验证错误 commit、工具版本、
# buildinfo 字段、摘要和二次解压不一致都会失败。

set -eu

PROJ=$(cd "$(dirname "$0")/.." && pwd)
ROOT=$PROJ
. "$PROJ/plugin/scripts/runtime_paths.sh"
. "$PROJ/plugin/scripts/kernel_manifest.sh"
. "$PROJ/tools/kernel-build-lib.sh"

TMP=$(mktemp -d /tmp/mlclash-kernel-test.XXXXXX)
trap 'rm -rf "$TMP"' EXIT HUP INT TERM
ok=0

pass() { echo "✅ $*"; ok=$((ok + 1)); }
fail() { echo "❌ $*"; exit 1; }
expect_fail() {
	_expect_label=$1
	shift
	if "$@" >/dev/null 2>&1; then
		fail "$_expect_label 本应失败"
	fi
	pass "$_expect_label"
}

# Shell 语法门槛
for script in \
	"$PROJ/build.sh" \
	"$PROJ/tools/build-kernel-official.sh" \
	"$PROJ/tools/build-merlin-package.sh" \
	"$PROJ/tools/kernel-build-lib.sh" \
	"$PROJ/plugin/scripts/runtime_paths.sh" \
	"$PROJ/plugin/scripts/kernel_manifest.sh" \
	"$PROJ/plugin/scripts/setup.sh" \
	"$PROJ/plugin/scripts/mlclash_ctl.sh" \
	"$PROJ/plugin/install.sh" \
	"$PROJ/plugin/uninstall.sh" \
	"$PROJ/plugin/merlin/install.sh" \
	"$PROJ/plugin/merlin/uninstall.sh" \
	"$PROJ/plugin/merlin/scripts/ctl.sh"; do
	sh -n "$script"
done
pass "构建、打包与安装脚本 sh -n"

# 3.2.1 发布标识在所有发行面同步，避免覆盖旧 v3.2.0。
release_version=$(cat "$PROJ/plugin/version")
[ "$release_version" = "3.2.1" ] || fail "plugin/version 不是 3.2.1"
grep -Fq 'const panelVersion = "3.2.1"' "$PROJ/cmd/mlclash-panel/main.go" ||
	fail "panelVersion 未同步"
grep -Fq 'var PKG_VERSION = "3.2.1"' "$PROJ/plugin/webs/Module_mlclash.asp" ||
	fail "ASP 版本未同步"
grep -Fq "MM.VERSION = '3.2.1'" "$PROJ/cmd/mlclash-panel/web/js/00-core.js" ||
	fail "Web 版本未同步"
grep -Fq "default: '3.2.1'" "$PROJ/.github/workflows/release.yml" ||
	fail "Release 默认版本未同步"
pass "3.2.1 版本标识同步"

if command -v shellcheck >/dev/null 2>&1; then
	shellcheck -s sh "$PROJ/tools/build-kernel-official.sh" \
		"$PROJ/tools/kernel-build-lib.sh" \
		"$PROJ/plugin/scripts/runtime_paths.sh" \
		"$PROJ/plugin/scripts/kernel_manifest.sh" \
		"$PROJ/tests/kernel_build_test.sh"
	pass "shellcheck"
fi

expect_fail "固定 commit 不符" \
	kb_require_equal deadbeef "$MLCLASH_KERNEL_COMMIT" "commit"
expect_fail "Go 版本不符" \
	kb_require_tool_version go "go version go1.25.9 linux/amd64" "go version go${MLCLASH_KERNEL_GO_VERSION}"
expect_fail "UPX 版本不符" \
	kb_require_tool_version upx "upx 4.2.4" "upx ${MLCLASH_KERNEL_UPX_VERSION}"

cat >"$TMP/buildinfo" <<EOF
go_version=go${MLCLASH_KERNEL_GO_VERSION}
	build	-tags=${MLCLASH_KERNEL_TAGS}
	build	CGO_ENABLED=${MLCLASH_KERNEL_CGO}
	build	GOOS=${MLCLASH_KERNEL_GOOS}
	build	GOARCH=${MLCLASH_KERNEL_GOARCH}
	build	GOARM=${MLCLASH_KERNEL_GOARM}
	build	vcs=git
	build	vcs.revision=${MLCLASH_KERNEL_COMMIT}
	build	vcs.modified=false
EOF
kb_validate_build_info_file "$TMP/buildinfo"
pass "正确 buildinfo 门槛"

sed 's/vcs.modified=false/vcs.modified=true/' "$TMP/buildinfo" >"$TMP/modified"
expect_fail "buildinfo modified=true" kb_validate_build_info_file "$TMP/modified"
sed 's/no_zerotier/with_zerotier/' "$TMP/buildinfo" >"$TMP/tags"
expect_fail "buildinfo tag 不符" kb_validate_build_info_file "$TMP/tags"
sed 's/GOARM=7/GOARM=6/' "$TMP/buildinfo" >"$TMP/goarm"
expect_fail "buildinfo GOARM 不符" kb_validate_build_info_file "$TMP/goarm"
sed 's/go1.26.12/go1.26.11/' "$TMP/buildinfo" >"$TMP/gover"
expect_fail "buildinfo Go 版本不符" kb_validate_build_info_file "$TMP/gover"

printf 'expected\n' >"$TMP/a"
printf 'different\n' >"$TMP/b"
kb_require_sha256 "$TMP/a" "$(mlclash_sha256_file "$TMP/a")"
pass "正确摘要"
expect_fail "摘要不符" kb_require_sha256 "$TMP/b" "$(mlclash_sha256_file "$TMP/a")"
expect_fail "Go 可执行文件摘要未登记" \
	kb_require_sha256 "$TMP/b" "$MLCLASH_GO_BINARY_SHA256_DARWIN_ARM64"
expect_fail "系统/覆盖 UPX 可执行文件摘要未登记" \
	kb_require_sha256 "$TMP/b" "$MLCLASH_UPX_BINARY_SHA256_DARWIN_ARM64"
mkdir -p "$TMP/go-a/pkg/tool/linux_amd64" "$TMP/go-b/pkg/tool/linux_amd64"
printf 'official compiler\n' >"$TMP/go-a/pkg/tool/linux_amd64/compile"
cp "$TMP/go-a/pkg/tool/linux_amd64/compile" "$TMP/go-b/pkg/tool/linux_amd64/compile"
kb_require_same_trees "$TMP/go-a" "$TMP/go-b" "Go 工具树"
pass "完整 Go 工具树一致"
printf 'tampered\n' >"$TMP/go-b/pkg/tool/linux_amd64/compile"
expect_fail "pkg/tool 编译器被篡改" kb_require_same_trees "$TMP/go-a" "$TMP/go-b" "Go 工具树"
kb_require_same_files "$TMP/a" "$TMP/a" "相同解压文件"
pass "二次解压一致"
expect_fail "二次解压不一致" kb_require_same_files "$TMP/a" "$TMP/b" "二次解压"

# 旧的 fork release 路径不得回到构建/打包默认路径。
if grep -R -q 'fanghengxuan/mihomo' \
	"$PROJ/build.sh" "$PROJ/tools" "$PROJ/cmd/mlclash-panel/kernelupdate.go"; then
	fail "仍存在旧 fork 内核来源"
fi
pass "旧 fork 内核来源已移除"

grep -Eq "kernelSHA256[[:space:]]+= \"$MLCLASH_KERNEL_UPX_SHA256\"" \
	"$PROJ/cmd/mlclash-panel/kernelupdate.go" ||
	fail "面板在线更新 SHA 与固定清单不一致"
grep -Eq "kernelAssetName[[:space:]]+= \"$MLCLASH_KERNEL_FILENAME\"" \
	"$PROJ/cmd/mlclash-panel/kernelupdate.go" ||
	fail "面板在线更新文件名与固定清单不一致"
grep -Eq "kernelBuildInfoSHA256[[:space:]]+= \"$MLCLASH_KERNEL_BUILDINFO_SHA256\"" \
	"$PROJ/cmd/mlclash-panel/kernelupdate.go" ||
	fail "面板在线更新 buildinfo SHA 与固定清单不一致"
pass "面板在线更新与固定清单一致"

# 构建工具链只能使用归档+解压后二进制两级登记值，且环境必须从空环境构造。
grep -Fq "kb_require_sha256 \"\$GO\" \"\$GO_BINARY_SHA\"" "$PROJ/tools/build-kernel-official.sh" ||
	fail "缓存 Go 未校验二进制 SHA"
grep -Fq "kb_require_sha256 \"\$UPX\" \"\$UPX_BINARY_SHA\"" "$PROJ/tools/build-kernel-official.sh" ||
	fail "UPX/MLCLASH_UPX_BIN 未校验二进制 SHA"
grep -Fq 'verify_go_tree' "$PROJ/tools/build-kernel-official.sh" ||
	fail "Go 工具链未做整树复验"
if grep -Eq 'CACHE/toolchain|command -v upx|\$[{]?MLCLASH_UPX_BIN([}:]|$)' "$PROJ/tools/build-kernel-official.sh"; then
	fail "构建脚本仍可复用可写缓存工具或系统 UPX"
fi
pass "工具链每次从固定归档独占解压并整树复验"
grep -Fq 'env -i' "$PROJ/tools/build-kernel-official.sh" || fail "构建环境未使用 env -i"
for required in \
	'GOENV=off' 'GOWORK=off' 'GOTOOLCHAIN=local' \
	'GOPROXY=https://proxy.golang.org,direct' 'GOSUMDB=sum.golang.org' \
	'GOFLAGS=' 'CC=' 'CXX=' 'LD=' 'LDFLAGS='; do
	grep -Fq "$required" "$PROJ/tools/build-kernel-official.sh" ||
		fail "构建环境缺少固定/清理项：$required"
done
pass "工具链二进制摘要与空环境构建门槛"

# 安装器不得从同包可写 manifest 获取信任值；必须内嵌固定摘要，并只从共享库获取
# 工具探测/摘要计算，避免再次出现 BusyBox 缺少 command 时的空摘要。
for installer in \
	"$PROJ/plugin/install.sh" \
	"$PROJ/plugin/merlin/install.sh"; do
	grep -Fq "$MLCLASH_KERNEL_UPX_SHA256" "$installer" || fail "安装器未内嵌固定 kernel SHA：$installer"
	grep -Fq "$MLCLASH_KERNEL_BUILDINFO_SHA256" "$installer" || fail "安装器未内嵌固定 buildinfo SHA：$installer"
	grep -Fq 'scripts/runtime_paths.sh' "$installer" ||
		fail "安装器未加载共享固件工具探针：$installer"
	if grep -Eq '^[[:space:]]*\.[[:space:]].*kernel_manifest\.sh' "$installer"; then
		fail "安装器仍从可写包 manifest 读取信任值：$installer"
	fi
done
grep -Fq "\${MLCLASH_TRUSTED_KERNEL_SHA256:-}" "$PROJ/plugin/scripts/setup.sh" ||
	fail "setup 未要求安装器注入的信任根"
grep -Fq "\${MLCLASH_TRUSTED_BUILDINFO_SHA256:-}" "$PROJ/plugin/scripts/setup.sh" ||
	fail "setup 未要求安装器注入的 buildinfo 信任根"
grep -Fq 'scripts/runtime_paths.sh' "$PROJ/plugin/scripts/setup.sh" ||
	fail "setup 未加载共享固件工具探针"
if grep -Eq '^[[:space:]]*\.[[:space:]].*kernel_manifest\.sh' "$PROJ/plugin/scripts/setup.sh"; then
	fail "setup 仍从可写包 manifest 读取信任值"
fi
grep -Fq 'dgst -sha256' "$PROJ/plugin/scripts/runtime_paths.sh" ||
	fail "共享探针未调用 openssl dgst -sha256"
grep -Fq -- '--list 2>/dev/null | grep -qx sha256sum' "$PROJ/plugin/scripts/runtime_paths.sh" ||
	fail "共享探针未实际探测 BusyBox sha256sum applet"
for runtime_script in \
	"$PROJ/plugin/scripts/runtime_paths.sh" \
	"$PROJ/plugin/scripts/kernel_manifest.sh" \
	"$PROJ/plugin/scripts/setup.sh" \
	"$PROJ/plugin/scripts/mlclash_ctl.sh" \
	"$PROJ/plugin/install.sh" \
	"$PROJ/plugin/uninstall.sh" \
	"$PROJ/plugin/merlin/install.sh" \
	"$PROJ/plugin/merlin/uninstall.sh" \
	"$PROJ/plugin/merlin/scripts/ctl.sh"; do
	if grep -v '^[[:space:]]*#' "$runtime_script" |
		grep -Eq '(^|[^A-Za-z0-9_])command([[:space:]]|$)'; then
		fail "固件运行时脚本仍依赖 command 内建：$runtime_script"
	fi
done
pass "安装器内嵌信任根与无 sha256sum 固件兼容路径"

# Release 只能创建新 tag；已存在、无法确认 404 或版本不符都必须失败。
mkdir -p "$TMP/bin"
cat >"$TMP/bin/gh" <<'EOF'
#!/bin/sh
case "${GH_MODE:-missing}" in
	exists) echo "ref exists"; exit 0 ;;
	missing) echo "gh: Not Found (HTTP 404)"; exit 1 ;;
	unknown) echo "connection refused"; exit 1 ;;
esac
EOF
chmod +x "$TMP/bin/gh"
PATH="$TMP/bin:$PATH" GITHUB_REPOSITORY=owner/repo GH_MODE=missing \
	"$PROJ/tools/check-release-tag.sh" 3.2.1 >/dev/null
pass "新 Release tag 不存在时允许"
expect_fail "已存在 Release tag 拒绝" \
	env PATH="$TMP/bin:$PATH" GITHUB_REPOSITORY=owner/repo GH_MODE=exists \
	"$PROJ/tools/check-release-tag.sh" 3.2.1
expect_fail "无法确认 tag 404 时拒绝" \
	env PATH="$TMP/bin:$PATH" GITHUB_REPOSITORY=owner/repo GH_MODE=unknown \
	"$PROJ/tools/check-release-tag.sh" 3.2.1
if grep -Fq -- '--clobber' "$PROJ/.github/workflows/release.yml"; then
	fail "Release 工作流仍允许覆盖资产"
fi
pass "Release 禁止覆盖资产"

echo "全部供应链负向检查通过（${ok} 项）"
