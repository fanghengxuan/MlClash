#!/bin/sh

kb_fail() {
	echo "错误：$*" >&2
	return 1
}

kb_require_equal() {
	_kb_actual=$1
	_kb_expected=$2
	_kb_label=$3
	[ "$_kb_actual" = "$_kb_expected" ] ||
		{ kb_fail "$_kb_label 不符：$_kb_actual != $_kb_expected"; return 1; }
}

kb_require_tool_version() {
	_kb_command=$1
	_kb_actual=$2
	_kb_expected=$3
	case "$_kb_actual" in
		"$_kb_expected"|"$_kb_expected "*|*" $_kb_expected "*|*" $_kb_expected") return 0 ;;
		*) kb_fail "$_kb_command 版本不符：$_kb_actual != $_kb_expected"; return 1 ;;
	esac
}

kb_require_sha256() {
	_kb_file=$1
	_kb_expected=$2
	. "$ROOT/plugin/scripts/runtime_paths.sh"
	. "$ROOT/plugin/scripts/kernel_manifest.sh"
	_kb_actual=$(mlclash_sha256_file "$_kb_file") || return 1
	kb_require_equal "$_kb_actual" "$_kb_expected" "SHA-256"
}

kb_require_same_files() {
	_kb_left=$1
	_kb_right=$2
	_kb_label=$3
	cmp -s "$_kb_left" "$_kb_right" ||
		{ kb_fail "$_kb_label 不一致"; return 1; }
}

kb_require_same_trees() {
	_kb_left_tree=$1
	_kb_right_tree=$2
	_kb_label=$3
	if command -v diff >/dev/null 2>&1; then
		diff -qr "$_kb_left_tree" "$_kb_right_tree" >/dev/null ||
			{ kb_fail "$_kb_label 目录中文件不一致"; return 1; }
		return 0
	fi
	kb_fail "缺少 diff，无法核验目录：$_kb_label"
	return 1
}

kb_validate_build_info_file() {
	_kb_info=$1
	[ -s "$_kb_info" ] || { kb_fail "buildinfo 为空：$_kb_info"; return 1; }
	grep -Fq "go_version=go${MLCLASH_KERNEL_GO_VERSION}" "$_kb_info" ||
		{ kb_fail "buildinfo Go 版本不符"; return 1; }
	grep -Fq "	build	-tags=${MLCLASH_KERNEL_TAGS}" "$_kb_info" ||
		{ kb_fail "buildinfo tags 不符"; return 1; }
	grep -Fq "	build	CGO_ENABLED=${MLCLASH_KERNEL_CGO}" "$_kb_info" ||
		{ kb_fail "buildinfo CGO_ENABLED 不符"; return 1; }
	grep -Fq "	build	GOOS=${MLCLASH_KERNEL_GOOS}" "$_kb_info" ||
		{ kb_fail "buildinfo GOOS 不符"; return 1; }
	grep -Fq "	build	GOARCH=${MLCLASH_KERNEL_GOARCH}" "$_kb_info" ||
		{ kb_fail "buildinfo GOARCH 不符"; return 1; }
	grep -Fq "	build	GOARM=${MLCLASH_KERNEL_GOARM}" "$_kb_info" ||
		{ kb_fail "buildinfo GOARM 不符"; return 1; }
	grep -Fq "	build	vcs.revision=${MLCLASH_KERNEL_COMMIT}" "$_kb_info" ||
		{ kb_fail "buildinfo commit 不符"; return 1; }
	grep -Fq "	build	vcs.modified=false" "$_kb_info" ||
		{ kb_fail "buildinfo 不是干净源码"; return 1; }
}
