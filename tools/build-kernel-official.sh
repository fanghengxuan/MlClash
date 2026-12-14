#!/bin/sh
# 从固定的 MetaCubeX/mihomo 官方提交构建、UPX 并验证 ARMv7 内核。
# 用法：
#   ./tools/build-kernel-official.sh          # 缓存有效则复用，否则构建
#   ./tools/build-kernel-official.sh --no-build
#   ./tools/build-kernel-official.sh --rebuild
#   ./tools/build-kernel-official.sh --verify

set -eu
# 不继承调用者的 PATH；系统工具仅从标准受信目录查找。
PATH=/usr/bin:/bin:/usr/sbin:/sbin
export PATH

ROOT=$(cd "$(dirname "$0")/.." && pwd)
. "$ROOT/plugin/scripts/runtime_paths.sh"
. "$ROOT/plugin/scripts/kernel_manifest.sh"
. "$ROOT/tools/kernel-build-lib.sh"

CACHE=${MLCLASH_KERNEL_CACHE:-"$ROOT/.cache/kernel"}
OUT="$CACHE/$MLCLASH_KERNEL_FILENAME"
INFO="$CACHE/$MLCLASH_KERNEL_BUILDINFO_FILENAME"
MODE=build
for arg in "$@"; do
	case "$arg" in
		--no-build) MODE=cache ;;
		--rebuild) MODE=rebuild ;;
		--verify) MODE=verify ;;
		*) echo "未知参数：$arg" >&2; exit 2 ;;
	esac
done

verify_bundle() {
	mlclash_verify_kernel_bundle "$OUT" "$INFO"
	kb_validate_build_info_file "$INFO"
}

if [ "$MODE" != rebuild ] && [ -s "$OUT" ] && [ -s "$INFO" ]; then
	verify_bundle
	echo ">>> 已校验固定内核缓存：$OUT"
	exit 0
fi
if [ "$MODE" = verify ]; then
	verify_bundle
	echo ">>> 固定内核缓存校验通过"
	exit 0
fi
if [ "$MODE" = cache ]; then
	echo "缓存中没有固定内核，且指定了 --no-build：$OUT" >&2
	exit 1
fi

need() {
	command -v "$1" >/dev/null 2>&1 || {
		echo "缺少命令：$1" >&2
		exit 1
	}
}
need curl
need git
need tar
need gzip

host_os=$(uname -s | tr '[:upper:]' '[:lower:]')
host_arch=$(uname -m)
case "$host_os-$host_arch" in
	darwin-arm64)
		GO_ARCHIVE=go1.26.12.darwin-arm64.tar.gz
		GO_ARCHIVE_SHA=$MLCLASH_GO_ARCHIVE_SHA256_DARWIN_ARM64
		GO_BINARY_SHA=$MLCLASH_GO_BINARY_SHA256_DARWIN_ARM64
		;;
	linux-x86_64)
		GO_ARCHIVE=go1.26.12.linux-amd64.tar.gz
		GO_ARCHIVE_SHA=$MLCLASH_GO_ARCHIVE_SHA256_LINUX_AMD64
		GO_BINARY_SHA=$MLCLASH_GO_BINARY_SHA256_LINUX_AMD64
		;;
	linux-aarch64|linux-arm64)
		GO_ARCHIVE=go1.26.12.linux-arm64.tar.gz
		GO_ARCHIVE_SHA=$MLCLASH_GO_ARCHIVE_SHA256_LINUX_ARM64
		GO_BINARY_SHA=$MLCLASH_GO_BINARY_SHA256_LINUX_ARM64
		;;
	*)
		echo "不支持的构建宿主：$host_os/$host_arch" >&2
		exit 1
		;;
esac

mkdir -p "$CACHE"
TMP=$(mktemp -d "${TMPDIR:-/tmp}/mlclash-kernel-build.XXXXXX")
cleanup() {
	chmod -R u+w "$TMP" 2>/dev/null || true
	rm -rf "$TMP"
}
trap cleanup EXIT HUP INT TERM
mkdir -p "$TMP/home"

clean_git() {
	env -i HOME="$TMP/home" TMPDIR="$TMP" TZ=UTC LANG=C LC_ALL=C \
		PATH=/usr/bin:/bin:/usr/sbin:/sbin GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
		git "$@"
}

clean_env() {
	env -i \
		HOME="$TMP/home" TMPDIR="$TMP" TZ=UTC LANG=C LC_ALL=C \
		PATH="$TMP/toolchain/go/bin:/usr/bin:/bin:/usr/sbin:/sbin" \
		SOURCE_DATE_EPOCH="$MLCLASH_KERNEL_SOURCE_DATE_EPOCH" \
		GOMAXPROCS=2 \
		GOENV=off GOWORK=off GOTOOLCHAIN=local GO111MODULE=on \
		GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org \
		GOFLAGS= CC= CXX= LD= LDFLAGS= CGO_CFLAGS= CGO_CPPFLAGS= CGO_CXXFLAGS= CGO_LDFLAGS= \
		"$@"
}

if [ -n "${MLCLASH_GO_ARCHIVE:-}" ]; then
	go_archive=$MLCLASH_GO_ARCHIVE
	[ -f "$go_archive" ] || { echo "MLCLASH_GO_ARCHIVE 不存在：$go_archive" >&2; exit 1; }
else
	go_archive="$TMP/$GO_ARCHIVE"
	echo ">>> 下载官方 Go ${MLCLASH_KERNEL_GO_VERSION}：$GO_ARCHIVE"
	curl -fL --retry 3 -o "$go_archive" "https://go.dev/dl/$GO_ARCHIVE"
fi
kb_require_sha256 "$go_archive" "$GO_ARCHIVE_SHA"
mkdir -p "$TMP/toolchain"
tar -xzf "$go_archive" -C "$TMP/toolchain"
GO="$TMP/toolchain/go/bin/go"
kb_require_sha256 "$GO" "$GO_BINARY_SHA"
GO_VERSION=$(clean_env "$GO" version)
kb_require_tool_version go "$GO_VERSION" "go version go${MLCLASH_KERNEL_GO_VERSION}"

verify_go_tree() {
	kb_require_sha256 "$go_archive" "$GO_ARCHIVE_SHA"
	rm -rf "$TMP/toolchain-verify"
	mkdir -p "$TMP/toolchain-verify"
	tar -xzf "$go_archive" -C "$TMP/toolchain-verify"
	kb_require_same_trees "$TMP/toolchain/go" "$TMP/toolchain-verify/go" "解压后 Go 工具链"
}
verify_go_tree
if [ "${MLCLASH_TEST_TAMPER_PKG_TOOL:-0}" = "1" ]; then
	# 负向测试：模拟解压后的 pkg/tool 编译器被替换；整树复验必须拒绝。
	tamper_tool=$(find "$TMP/toolchain/go/pkg/tool" -type f -name compile -print -quit)
	[ -n "$tamper_tool" ] || { echo "找不到用于篡改测试的 compile 工具" >&2; exit 1; }
	printf '\nTAMPERED\n' >>"$tamper_tool"
	verify_go_tree
fi

case "$host_os-$host_arch" in
	darwin-arm64)
		UPX_ARCHIVE_SHA=$MLCLASH_UPX_ARCHIVE_SHA256_DARWIN_ARM64
		UPX_BINARY_SHA=$MLCLASH_UPX_BINARY_SHA256_DARWIN_ARM64
		UPX_MEMBER=upx/5.3.1
		UPX_BIN_RELATIVE=bin/upx
		UPX_ARCHIVE_FORMAT=gz
		UPX_ARCHIVE_URL=$MLCLASH_UPX_ARCHIVE_URL_DARWIN_ARM64
		;;
	linux-x86_64)
		UPX_ARCHIVE_SHA=$MLCLASH_UPX_ARCHIVE_SHA256_LINUX_AMD64
		UPX_BINARY_SHA=$MLCLASH_UPX_BINARY_SHA256_LINUX_AMD64
		UPX_MEMBER=upx-${MLCLASH_KERNEL_UPX_VERSION}-amd64_linux
		UPX_BIN_RELATIVE=upx
		UPX_ARCHIVE_FORMAT=xz
		UPX_ARCHIVE_URL="https://github.com/upx/upx/releases/download/v${MLCLASH_KERNEL_UPX_VERSION}/upx-${MLCLASH_KERNEL_UPX_VERSION}-amd64_linux.tar.xz"
		;;
	*) echo "宿主没有登记的 UPX 可执行文件摘要：$host_os/$host_arch" >&2; exit 1 ;;
esac

if [ -n "${MLCLASH_UPX_ARCHIVE:-}" ]; then
	upx_archive=$MLCLASH_UPX_ARCHIVE
	[ -f "$upx_archive" ] || { echo "MLCLASH_UPX_ARCHIVE 不存在：$upx_archive" >&2; exit 1; }
else
	upx_archive="$TMP/upx-archive.tar.$UPX_ARCHIVE_FORMAT"
	if [ "$host_os-$host_arch" = darwin-arm64 ]; then
		token=$(curl -fsSL "https://ghcr.io/token?service=ghcr.io&scope=repository:homebrew/core/upx:pull" |
			sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
		[ -n "$token" ] || { echo "获取 Homebrew bottle 只读 token 失败" >&2; exit 1; }
		curl -fL --retry 3 -H "Authorization: Bearer $token" -o "$upx_archive" "$UPX_ARCHIVE_URL"
	else
		curl -fL --retry 3 -o "$upx_archive" "$UPX_ARCHIVE_URL"
	fi
fi
kb_require_sha256 "$upx_archive" "$UPX_ARCHIVE_SHA"
extract_upx() {
	target=$1
	mkdir -p "$target"
	if [ "$UPX_ARCHIVE_FORMAT" = gz ]; then
		tar -xzf "$upx_archive" -C "$target"
	else
		tar -xJf "$upx_archive" -C "$target"
	fi
}
extract_upx "$TMP/upx-toolchain"
UPX="$TMP/upx-toolchain/$UPX_MEMBER/$UPX_BIN_RELATIVE"
kb_require_sha256 "$UPX" "$UPX_BINARY_SHA"
extract_upx "$TMP/upx-verify"
kb_require_same_trees "$TMP/upx-toolchain/$UPX_MEMBER" "$TMP/upx-verify/$UPX_MEMBER" "解压后 UPX 工具"
UPX_VERSION=$("$UPX" --version | head -1)
kb_require_tool_version upx "$UPX_VERSION" "upx $MLCLASH_KERNEL_UPX_VERSION"

source="$TMP/source"
clean_git init -q "$source"
clean_git -C "$source" remote add origin https://github.com/MetaCubeX/mihomo.git
echo ">>> 获取官方 mihomo ${MLCLASH_KERNEL_VERSION} commit ${MLCLASH_KERNEL_COMMIT}"
clean_git -C "$source" fetch -q --depth=1 origin "$MLCLASH_KERNEL_COMMIT" \
	"refs/tags/${MLCLASH_KERNEL_VERSION}:refs/tags/${MLCLASH_KERNEL_VERSION}"
clean_git -C "$source" checkout -q --detach "$MLCLASH_KERNEL_COMMIT"
head=$(clean_git -C "$source" rev-parse HEAD)
kb_require_equal "$head" "$MLCLASH_KERNEL_COMMIT" "mihomo commit"
tag_commit=$(clean_git -C "$source" rev-list -n 1 "refs/tags/${MLCLASH_KERNEL_VERSION}")
kb_require_equal "$tag_commit" "$MLCLASH_KERNEL_COMMIT" "mihomo version tag"
[ -z "$(clean_git -C "$source" status --porcelain)" ] ||
	{ kb_fail "官方源码检出不是干净状态"; exit 1; }

build_once() {
	out=$1
	gopath=$2
	modcache=$3
	gocache=$4
	mkdir -p "$gopath" "$modcache" "$gocache" "$TMP/home"
	echo ">>> 全新隔离环境中构建并填充临时 module cache"
	(
		cd "$source"
		clean_env GOPATH="$gopath" GOMODCACHE="$modcache" GOCACHE="$gocache" \
			CGO_ENABLED="$MLCLASH_KERNEL_CGO" \
			GOOS="$MLCLASH_KERNEL_GOOS" GOARCH="$MLCLASH_KERNEL_GOARCH" GOARM="$MLCLASH_KERNEL_GOARM" \
			"$GO" build -tags "$MLCLASH_KERNEL_TAGS" -trimpath \
			-ldflags "-X 'github.com/metacubex/mihomo/constant.Version=${MLCLASH_KERNEL_VERSION}' -X 'github.com/metacubex/mihomo/constant.BuildTime=${MLCLASH_KERNEL_BUILD_TIME}' -w -s -buildid=" \
			-o "$out" .
	)
	[ -z "$(clean_git -C "$source" status --porcelain)" ] ||
		{ kb_fail "构建后官方源码不再干净"; exit 1; }
}

echo ">>> 第一次可复现构建"
build_once "$TMP/build1" "$TMP/gopath1" "$TMP/modcache1" "$TMP/gocache1"
echo ">>> 第二次可复现构建"
verify_go_tree
build_once "$TMP/build2" "$TMP/gopath2" "$TMP/modcache2" "$TMP/gocache2"
actual=$(mlclash_sha256_file "$TMP/build1") || exit 1
size=$(wc -c <"$TMP/build1" | tr -d ' ')
kb_require_equal "$actual" "$MLCLASH_KERNEL_NOUPX_SHA256" "无 UPX SHA-256"
kb_require_equal "$size" "$MLCLASH_KERNEL_NOUPX_SIZE" "无 UPX 大小"
kb_require_same_files "$TMP/build1" "$TMP/build2" "两次构建"

{
	printf 'go_version=go%s\n' "$MLCLASH_KERNEL_GO_VERSION"
	clean_env "$GO" version -m "$TMP/build1" | tail -n +2
} >"$TMP/buildinfo1"
{
	printf 'go_version=go%s\n' "$MLCLASH_KERNEL_GO_VERSION"
	clean_env "$GO" version -m "$TMP/build2" | tail -n +2
} >"$TMP/buildinfo2"
kb_require_same_files "$TMP/buildinfo1" "$TMP/buildinfo2" "两次 buildinfo"
kb_validate_build_info_file "$TMP/buildinfo1"
info_sha=$(mlclash_sha256_file "$TMP/buildinfo1") || exit 1
kb_require_equal "$info_sha" "$MLCLASH_KERNEL_BUILDINFO_SHA256" "buildinfo SHA-256"

cp "$TMP/build1" "$TMP/candidate1"
cp "$TMP/build2" "$TMP/candidate2"
echo ">>> UPX 压缩两次"
"$UPX" --best --lzma "$TMP/candidate1" >/dev/null
"$UPX" --best --lzma "$TMP/candidate2" >/dev/null
kb_require_same_files "$TMP/candidate1" "$TMP/candidate2" "两次 UPX 输出"
upx_sha=$(mlclash_sha256_file "$TMP/candidate1") || exit 1
upx_size=$(wc -c <"$TMP/candidate1" | tr -d ' ')
kb_require_equal "$upx_sha" "$MLCLASH_KERNEL_UPX_SHA256" "UPX SHA-256"
kb_require_equal "$upx_size" "$MLCLASH_KERNEL_UPX_SIZE" "UPX 大小"
"$UPX" -t "$TMP/candidate1" >"$TMP/upx-test.log"

echo ">>> 二次反向解压并比对"
cp "$TMP/candidate1" "$TMP/unpacked1"
cp "$TMP/candidate1" "$TMP/unpacked2"
"$UPX" -d "$TMP/unpacked1" >/dev/null
"$UPX" -d "$TMP/unpacked2" >/dev/null
kb_require_same_files "$TMP/unpacked1" "$TMP/unpacked2" "二次反向解压"
kb_require_same_files "$TMP/unpacked1" "$TMP/build1" "反向解压与原制品"
unpacked_sha=$(mlclash_sha256_file "$TMP/unpacked1") || exit 1
kb_require_equal "$unpacked_sha" "$MLCLASH_KERNEL_NOUPX_SHA256" "反向解压 SHA-256"

mkdir -p "$CACHE"
cp "$TMP/candidate1" "$OUT.tmp"
cp "$TMP/buildinfo1" "$INFO.tmp"
chmod 755 "$OUT.tmp"
mv -f "$OUT.tmp" "$OUT"
mv -f "$INFO.tmp" "$INFO"
{
	printf '%s  %s\n' "$MLCLASH_KERNEL_UPX_SHA256" "$MLCLASH_KERNEL_FILENAME"
} >"$OUT.sha256"

verify_bundle
echo ">>> 固定 ARMv7 内核构建完成"
echo "    $OUT"
echo "    SHA-256 $MLCLASH_KERNEL_UPX_SHA256"
echo "    buildinfo $INFO"
