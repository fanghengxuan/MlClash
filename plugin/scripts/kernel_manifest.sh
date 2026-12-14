#!/bin/sh
# shellcheck disable=SC2034 # 本文件由构建/安装脚本 source，常量由调用方消费。
# 单一来源：构建、打包、安装器和测试共享的内核供应链固定值。

MLCLASH_KERNEL_VERSION=v1.19.35
MLCLASH_KERNEL_COMMIT=af0c8cd6fe314e01cad8bb6bfbe3df717262a1a0
MLCLASH_KERNEL_GO_VERSION=1.26.12
MLCLASH_KERNEL_UPX_VERSION=5.3.1
MLCLASH_KERNEL_TAGS=with_low_memory,no_fake_tcp,no_tailscale,no_easytier,no_zerotier
MLCLASH_KERNEL_GOOS=linux
MLCLASH_KERNEL_GOARCH=arm
MLCLASH_KERNEL_GOARM=7
MLCLASH_KERNEL_CGO=0
MLCLASH_KERNEL_BUILD_TIME=2026-12-14T09:56:00Z
MLCLASH_KERNEL_SOURCE_DATE_EPOCH=1797242160
MLCLASH_KERNEL_FILENAME=mihomo-linux-armv7-v1.19.35-af0c8cd6-go1.26.12-upx5.3.1
MLCLASH_KERNEL_BUILDINFO_FILENAME=mihomo-linux-armv7-v1.19.35-af0c8cd6-go1.26.12.buildinfo
MLCLASH_KERNEL_UPX_SHA256=b842f4ec34bec1532971bcf48b7e24d8c4813b180cb0fd9095a472dd86b82861
MLCLASH_KERNEL_UPX_SIZE=7919244
MLCLASH_KERNEL_NOUPX_SHA256=a169061cb75509126fb7aa3490b5210fedc76bd788ff4f9aa8ff85c71beca78f
MLCLASH_KERNEL_NOUPX_SIZE=34996350
MLCLASH_KERNEL_BUILDINFO_SHA256=bed7e625961c53e8698744ecd6a661f5edb8c11664776515c46684f13e4780e1

# 工具链归档与解压后可执行文件的两级固定摘要。新增宿主/工具二进制前必须先登记。
MLCLASH_GO_ARCHIVE_SHA256_DARWIN_ARM64=8b4ad658d0e26c675a8ea1577dd19720e0abaa71d1b74745fb780e271889674d
MLCLASH_GO_ARCHIVE_SHA256_LINUX_AMD64=625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f
MLCLASH_GO_ARCHIVE_SHA256_LINUX_ARM64=f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428
MLCLASH_GO_BINARY_SHA256_DARWIN_ARM64=95649cb14581fc4c0e9e164a3040f5591f827b83699df97fcba1d6b8e06286aa
MLCLASH_GO_BINARY_SHA256_LINUX_AMD64=1ab3b2ed59d179838467f14adbbbb9d0a852b203653aead268356465c3d4039f
MLCLASH_GO_BINARY_SHA256_LINUX_ARM64=322572f1d6c92bcf98a50ee9befbdaf480ed60f2a7504de3d887de8a466d6d7e

MLCLASH_UPX_ARCHIVE_SHA256_LINUX_AMD64=a559745c9de96101f77cab4a71c396556181b748fcade73e51cc5a6268dcecad
MLCLASH_UPX_ARCHIVE_URL_DARWIN_ARM64=https://ghcr.io/v2/homebrew/core/upx/blobs/sha256:050444ba5db9f251f4caa2f37e4113a926d08cf958e939d6c7c356dcc9708189
MLCLASH_UPX_ARCHIVE_SHA256_DARWIN_ARM64=050444ba5db9f251f4caa2f37e4113a926d08cf958e939d6c7c356dcc9708189
MLCLASH_UPX_BINARY_SHA256_LINUX_AMD64=8cdbad936829094c42bec43270e94449e2e45c0dea9b263bb539b23fe63af1e1
MLCLASH_UPX_BINARY_SHA256_DARWIN_ARM64=e221e74e79d8b155a391bcf16c7e2fb956cf32974da4712aa08136e93d0cb6cf

mlclash_fail() {
	echo "错误：$*" >&2
	return 1
}

mlclash_verify_kernel_buildinfo() {
	info=$1
	[ -s "$info" ] || { mlclash_fail "缺少内核 buildinfo：$info"; return 1; }
	actual=$(mlclash_sha256_file "$info") || return 1
	[ "$actual" = "$MLCLASH_KERNEL_BUILDINFO_SHA256" ] ||
		{ mlclash_fail "内核 buildinfo 摘要不符：$actual"; return 1; }
	grep -Fq "go_version=go${MLCLASH_KERNEL_GO_VERSION}" "$info" ||
		{ mlclash_fail "buildinfo Go 版本不是 ${MLCLASH_KERNEL_GO_VERSION}"; return 1; }
	grep -Fq "	build	-tags=${MLCLASH_KERNEL_TAGS}" "$info" ||
		{ mlclash_fail "buildinfo tags 不符"; return 1; }
	grep -Fq "	build	CGO_ENABLED=${MLCLASH_KERNEL_CGO}" "$info" ||
		{ mlclash_fail "buildinfo CGO 不符"; return 1; }
	grep -Fq "	build	GOOS=${MLCLASH_KERNEL_GOOS}" "$info" ||
		{ mlclash_fail "buildinfo GOOS 不符"; return 1; }
	grep -Fq "	build	GOARCH=${MLCLASH_KERNEL_GOARCH}" "$info" ||
		{ mlclash_fail "buildinfo GOARCH 不符"; return 1; }
	grep -Fq "	build	GOARM=${MLCLASH_KERNEL_GOARM}" "$info" ||
		{ mlclash_fail "buildinfo GOARM 不符"; return 1; }
	grep -Fq "	build	vcs.revision=${MLCLASH_KERNEL_COMMIT}" "$info" ||
		{ mlclash_fail "buildinfo commit 不符"; return 1; }
	grep -Fq "	build	vcs.modified=false" "$info" ||
		{ mlclash_fail "buildinfo 不是干净源码（vcs.modified=false 缺失）"; return 1; }
}

mlclash_verify_kernel_bundle() {
	kernel=$1
	info=${2:-"$kernel.buildinfo"}
	[ -f "$kernel" ] || { mlclash_fail "缺少内核：$kernel"; return 1; }
	actual_sha=$(mlclash_sha256_file "$kernel") || return 1
	[ "$actual_sha" = "$MLCLASH_KERNEL_UPX_SHA256" ] ||
		{ mlclash_fail "内核摘要不符：$actual_sha"; return 1; }
	mlclash_verify_kernel_buildinfo "$info"
}
