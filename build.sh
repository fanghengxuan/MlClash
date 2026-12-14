#!/bin/sh
# MlClash 构建脚本：交叉编译面板 + 拉取内核/规则 + 打包成软件中心可安装的 tar.gz
#
# 用法：
#   ./build.sh                        # 完整打包（固定官方 v1.19.35 ARMv7 内核）
#   ./build.sh --kernel /path/to/mihomo   # 仅接受与固定清单完全一致的制品
#   ./build.sh --no-download          # 只用本地缓存的内核与规则
#   ./build.sh --dev                  # 额外编译一个本机（darwin/arm64）可跑的 panel，便于本地调试
#   PANEL_UPX=1 ./build.sh            # 面板二进制用 UPX 压缩（jffs 紧张时用，解压后内存约 7MB）
#   NOKERNEL=1 ./build.sh             # 不带内核（内核在面板「检查更新」里下载或手动上传）
#
# 面板用 Go 1.23 构建（go.mod 就是 1.23）：新版工具链会把二进制做大约 1.4MB，
# 而软件中心要求 jffs 留 2MB 余量，容易导致「空间不足」装不上。
#
# 依赖：Go 1.23+（面板）、curl、tar、gzip；内核由固定工具链脚本构建

set -eu

ROOT=$(cd "$(dirname "$0")" && pwd)
. "$ROOT/plugin/scripts/runtime_paths.sh"
. "$ROOT/plugin/scripts/kernel_manifest.sh"

VERSION=$(cat "$ROOT/plugin/version" 2>/dev/null || echo 1.0.0)
KERNEL_SRC="${MIHOMO_BIN:-}"      # 外部内核路径（--kernel 或 MIHOMO_BIN 环境变量）
KERNEL_BIN=""                     # 最终打进包里的内核
EXTERNAL_KERNEL_INFO="${MIHOMO_BUILDINFO:-}"
CHNROUTE_URLS="https://cdn.jsdelivr.net/gh/hq450/fancyss@3.0/rules_ng/chnroute.txt
https://raw.githubusercontent.com/hq450/fancyss/3.0/rules_ng/chnroute.txt
https://gitee.com/raw/hq450/fancyss/3.0/rules_ng/chnroute.txt"
CACHE="$ROOT/.cache"
KERNEL_CACHE="$CACHE/kernel"
KERNEL_BIN="$KERNEL_CACHE/$MLCLASH_KERNEL_FILENAME"
KERNEL_INFO="$KERNEL_CACHE/$MLCLASH_KERNEL_BUILDINFO_FILENAME"
KERNEL_BUILDER="$ROOT/tools/build-kernel-official.sh"
DIST="$ROOT/dist"
STAGE="$DIST/stage"
PKG="MlClash_${VERSION}_armv7_koolshare"
if [ "${NOKERNEL:-0}" = "1" ]; then
	PKG="${PKG}_nokernel"
fi
GO=${GO:-go}

need() { command -v "$1" >/dev/null 2>&1 || { echo "缺少命令：$1"; exit 1; }; }
need "$GO"; need curl; need tar; need gzip

mkdir -p "$CACHE" "$DIST"

ensure_kernel() {
	if [ -n "$KERNEL_SRC" ]; then
		[ -f "$KERNEL_SRC" ] || { echo "找不到指定的内核：$KERNEL_SRC"; exit 1; }
		[ -n "$EXTERNAL_KERNEL_INFO" ] || EXTERNAL_KERNEL_INFO="$KERNEL_SRC.buildinfo"
		KERNEL_BIN=$KERNEL_SRC
		KERNEL_INFO=$EXTERNAL_KERNEL_INFO
	else
		"$KERNEL_BUILDER" "$@"
	fi
	mlclash_verify_kernel_bundle "$KERNEL_BIN" "$KERNEL_INFO"
	actual_size=$(wc -c <"$KERNEL_BIN" | tr -d ' ')
	[ "$actual_size" = "$MLCLASH_KERNEL_UPX_SIZE" ] ||
		{ echo "内核大小不符：$actual_size != $MLCLASH_KERNEL_UPX_SIZE"; exit 1; }
	echo ">>> 固定内核校验通过：$KERNEL_BIN"
}

fetch_rules() {
	out="$CACHE/chnroute.txt"
	if [ -s "$out" ]; then
		echo ">>> 使用缓存规则：$out"
		return 0
	fi
	echo ">>> 下载国内 IP 列表（fancyss rules_ng，多镜像回退）"
	echo "$CHNROUTE_URLS" | while read -r u; do
		[ -n "$u" ] || continue
		echo "    - $u"
		if curl -fL --retry 2 --connect-timeout 10 -m 120 -o "$out.part" "$u" && [ -s "$out.part" ]; then
			mv "$out.part" "$out"
			echo "    下载成功（$(wc -c < "$out") 字节）"
			break
		fi
		rm -f "$out.part"
	done
	[ -s "$out" ] || { echo "规则下载失败，可手动放入 $out"; exit 1; }
}

build_panel() {
	echo ">>> 交叉编译面板 (linux/arm GOARM=7)"
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
		"$GO" build -trimpath -ldflags "-s -w" -o "$CACHE/mlclash-panel-linux-armv7" "$ROOT/cmd/mlclash-panel"
		if [ "${PANEL_UPX:-0}" = "1" ] && command -v upx >/dev/null 2>&1; then
			cp -f "$CACHE/mlclash-panel-linux-armv7" "$CACHE/mlclash-panel-linux-armv7.upx"
			if upx --best --lzma "$CACHE/mlclash-panel-linux-armv7.upx" >/dev/null 2>&1; then
				mv "$CACHE/mlclash-panel-linux-armv7.upx" "$CACHE/mlclash-panel-linux-armv7"
				echo ">>> 面板已用 UPX 压缩（启动时占用更多内存）"
			else
				rm -f "$CACHE/mlclash-panel-linux-armv7.upx"
				echo ">>> UPX 压缩失败，使用未压缩面板"
			fi
		fi
	if command -v file >/dev/null 2>&1; then
		file "$CACHE/mlclash-panel-linux-armv7"
	fi
}

build_dev() {
	echo ">>> 编译本机调试版本"
	"$GO" build -o "$CACHE/mlclash-panel-local" "$ROOT/cmd/mlclash-panel"
}

stage_package() {
	rm -rf "$STAGE"
	mkdir -p "$STAGE/mlclash/bin" "$STAGE/mlclash/rules" "$STAGE/mlclash/scripts" "$STAGE/mlclash/webs" "$STAGE/mlclash/res"
	cp -f "$ROOT/plugin/install.sh" "$STAGE/mlclash/"
	cp -f "$ROOT/plugin/uninstall.sh" "$STAGE/mlclash/"
	cp -f "$ROOT/plugin/version" "$STAGE/mlclash/"
	# 软件中心靠这个标记判断离线包是不是 hnd 平台，缺了会直接拒绝安装
	printf 'hnd\n' > "$STAGE/mlclash/.valid"
	printf 'armv7l\n' > "$STAGE/mlclash/arch"
	cp -f "$ROOT"/plugin/scripts/* "$STAGE/mlclash/scripts/"
	cp -f "$ROOT/plugin/webs/Module_mlclash.asp" "$STAGE/mlclash/webs/"
	cp -f "$ROOT/plugin/res/icon-mlclash.png" "$STAGE/mlclash/res/"
	if [ "${NOKERNEL:-0}" = "1" ]; then
		rm -f "$STAGE/mlclash/bin/mihomo"
	else
		cp -f "$KERNEL_BIN" "$STAGE/mlclash/bin/mihomo"
		cp -f "$KERNEL_INFO" "$STAGE/mlclash/bin/mihomo.buildinfo"
	fi
	cp -f "$CACHE/mlclash-panel-linux-armv7" "$STAGE/mlclash/bin/mlclash-panel"
	cp -f "$CACHE/chnroute.txt" "$STAGE/mlclash/rules/chnroute.txt"
	chmod 755 "$STAGE/mlclash/install.sh" "$STAGE/mlclash/uninstall.sh" "$STAGE/mlclash/scripts/"*.sh
	chmod 644 "$STAGE/mlclash/version" "$STAGE/mlclash/.valid" "$STAGE/mlclash/arch" "$STAGE/mlclash/webs/Module_mlclash.asp" "$STAGE/mlclash/res/icon-mlclash.png"
	chmod 755 "$STAGE/mlclash/bin/mlclash-panel"
	if [ -f "$STAGE/mlclash/bin/mihomo" ]; then
		chmod 755 "$STAGE/mlclash/bin/mihomo"
		mlclash_verify_kernel_bundle "$STAGE/mlclash/bin/mihomo" "$STAGE/mlclash/bin/mihomo.buildinfo"
	fi
}

pack() {
	echo ">>> 打包 $PKG.tar.gz"
	( cd "$STAGE" && tar czf "$DIST/$PKG.tar.gz" mlclash )
	( cd "$DIST" && shasum -a 256 "$PKG.tar.gz" > "$PKG.tar.gz.sha256" 2>/dev/null || sha256sum "$PKG.tar.gz" > "$PKG.tar.gz.sha256" )
	echo
	echo "===================================================="
	ls -lh "$DIST/$PKG.tar.gz"
	cat "$DIST/$PKG.tar.gz.sha256"
	if [ -f "$STAGE/mlclash/bin/mihomo" ]; then
		echo "包内内核：$(wc -c < "$STAGE/mlclash/bin/mihomo") 字节  面板：$(wc -c < "$STAGE/mlclash/bin/mlclash-panel") 字节"
	else
		echo "包内不含内核（安装后在面板「设置 → mihomo 内核 → 检查更新」下载，或手动上传）"
		echo "面板：$(wc -c < "$STAGE/mlclash/bin/mlclash-panel") 字节"
	fi
	UNPACK_KB=$(du -sk "$STAGE" 2>/dev/null | awk '{print $1}')
	NEED_KB=$(( UNPACK_KB + 2048 ))
	echo "解压后占用： ${UNPACK_KB} KB（软件中心需 jffs ≥ ${NEED_KB} KB，含 2MB 预留）"
	if [ "$NEED_KB" -gt 17000 ]; then
		echo "!!! 提示：解压后偏大，18MB 级别的 jffs 可能装不下，可试 PANEL_UPX=1 重新打包"
	fi
	echo "安装：软件中心 → 离线安装 → 选择上面的 tar.gz"
	echo "===================================================="
}

MODE="full"
while [ $# -gt 0 ]; do
	case "$1" in
		--no-download) MODE="offline" ;;
		--dev) build_dev ;;
		--kernel)
			shift
			[ $# -gt 0 ] || { echo "--kernel 需要一个文件路径"; exit 1; }
			KERNEL_SRC="$1"
			;;
		--kernel=*) KERNEL_SRC="${1#--kernel=}" ;;
		*) echo "未知参数：$1"; exit 1 ;;
	esac
	shift
done

if [ "${NOKERNEL:-0}" != "1" ]; then
	if [ -n "$KERNEL_SRC" ]; then
		echo ">>> 校验外部内核：${KERNEL_BIN}（$(wc -c < "$KERNEL_BIN") 字节）"
		if command -v file >/dev/null 2>&1; then
			file "$KERNEL_BIN"
		fi
	else
		case "$MODE" in
			full)
				ensure_kernel
				fetch_rules
				;;
			offline)
				ensure_kernel --no-build
				[ -s "$CACHE/chnroute.txt" ] || { echo "缓存里没有规则"; exit 1; }
				;;
		esac
	fi
	ensure_kernel --no-build
fi
[ -s "$CACHE/chnroute.txt" ] || { [ -s "$CACHE/chnroute.txt" ] || fetch_rules; }

build_panel

# 前端一致性检查：HTML 结构 / id 引用 / cmd/mlclash-panel/web/js 语法 / 脚本顺序与版本戳 / 禁用模式
if command -v python3 >/dev/null 2>&1; then
	echo ">>> 前端一致性检查"
	python3 "$ROOT/tests/ui_check.py" || { echo "!!! 前端检查未通过，停止打包"; exit 1; }
fi

stage_package
pack
