#!/bin/sh
# 固件运行时工具探针回归：能在没有 command 内建的 shell 中工作，优先使用已登记
# 绝对路径，缺少 sha256sum/shasum/BusyBox applet 时只用 openssl，并在无工具或
# 无效摘要时失败关闭。

set -eu

PROJ=$(cd "$(dirname "$0")/.." && pwd)
ROOT=$(mktemp -d /tmp/mlclash-runtime-probe.XXXXXX)
trap 'rm -rf "$ROOT"' EXIT HUP INT TERM
passed=0

pass() {
	passed=$((passed + 1))
	echo "✅ $passed 项通过：$*"
}

fail() {
	echo "❌ $*" >&2
	exit 1
}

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
	sh -n "$runtime_script"
	if grep -v '^[[:space:]]*#' "$runtime_script" |
		grep -Eq '(^|[^A-Za-z0-9_])command([[:space:]]|$)'; then
		fail "运行时脚本仍使用 command：$runtime_script"
	fi
done
pass "全部固件运行时脚本语法通过且不调用 command"

mkdir -m 755 -p "$ROOT/trusted/usr/sbin" "$ROOT/trusted/usr/bin" "$ROOT/trusted/bin"
cp "$PROJ/plugin/scripts/runtime_paths.sh" "$ROOT/runtime_paths.sh"
sed -i '' \
	-e "s#^MLCLASH_RUNTIME_TRUSTED_ROOT=.*\$#MLCLASH_RUNTIME_TRUSTED_ROOT=$ROOT/trusted#" \
	"$ROOT/runtime_paths.sh" 2>/dev/null ||
	sed -i \
		-e "s#^MLCLASH_RUNTIME_TRUSTED_ROOT=.*\$#MLCLASH_RUNTIME_TRUSTED_ROOT=$ROOT/trusted#" \
		"$ROOT/runtime_paths.sh"

cat >"$ROOT/trusted/usr/sbin/openssl" <<'EOF'
#!/bin/sh
case "${MLCLASH_PROBE_MODE:-valid}" in
	missing) exit 127 ;;
	invalid)
		echo "SHA2-256(not-a-file)= definitely-not-a-digest"
		exit 0
		;;
esac
for arg in "$@"; do file=$arg; done
echo "SHA2-256($file)= $MLCLASH_PROBE_EXPECTED"
EOF
chmod 755 "$ROOT/trusted/usr/sbin/openssl"

cat >"$ROOT/trusted/bin/busybox" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "--list" ]; then
	echo ls
	echo cat
	exit 0
fi
exit 127
EOF
chmod 755 "$ROOT/trusted/bin/busybox"

for spec in \
	"iptables:trusted/usr/sbin/iptables" \
	"ip6tables:trusted/usr/sbin/ip6tables" \
	"nohup:trusted/usr/bin/nohup" \
	"curl:trusted/usr/sbin/curl" \
	"wget:trusted/usr/sbin/wget"; do
	tool=${spec%%:*}
	rel=${spec#*:}
	printf '#!/bin/sh\nexit 0\n' >"$ROOT/$rel"
	chmod 755 "$ROOT/$rel"
done

mkdir -m 755 -p "$ROOT/utils"
for util in awk grep tr; do
	host_tool=$(command -v "$util")
	ln -s "$host_tool" "$ROOT/utils/$util"
done

payload="$ROOT/payload"
printf 'runtime-openssl-probe\n' >"$payload"
set -- $(shasum -a 256 "$payload")
expected=$1

TRUSTED="$ROOT/trusted" PATH="$ROOT/utils" /bin/bash -c '
command() { return 127; }
. "$1"
for spec in \
	"openssl:$TRUSTED/usr/sbin/openssl" \
	"busybox:$TRUSTED/bin/busybox" \
	"iptables:$TRUSTED/usr/sbin/iptables" \
	"ip6tables:$TRUSTED/usr/sbin/ip6tables" \
	"nohup:$TRUSTED/usr/bin/nohup" \
	"curl:$TRUSTED/usr/sbin/curl" \
	"wget:$TRUSTED/usr/sbin/wget"; do
	name=${spec%%:*}
	want=${spec#*:}
	got=$(mlclash_find_tool "$name") || exit 1
	[ "$got" = "$want" ] || exit 1
done
' runtime-probe "$ROOT/runtime_paths.sh" ||
	fail "没有 command 时未按固件绝对路径找到工具"
pass "缺少 command 时优先命中 TUF-AX3000 路径的 openssl/BusyBox/iptables/ip6tables/nohup/curl/wget"

got=$(MLCLASH_PROBE_EXPECTED="$expected" PATH="$ROOT/utils" /bin/bash -c '
command() { return 127; }
. "$1"
mlclash_sha256_file "$2"
' runtime-probe "$ROOT/runtime_paths.sh" "$payload") ||
	fail "没有 command、仅 openssl 可用时摘要失败"
[ "$got" = "$expected" ] || fail "仅 openssl 可用时摘要错误：$got"
pass "缺少 command、无 sha256sum/shasum/applet 时 openssl 返回正确摘要"

if MLCLASH_PROBE_MODE=invalid MLCLASH_PROBE_EXPECTED="$expected" PATH="$ROOT/utils" /bin/bash -c '
command() { return 127; }
. "$1"
mlclash_sha256_file "$2" >/dev/null
' runtime-probe "$ROOT/runtime_paths.sh" "$payload"; then
	fail "openssl 返回无效摘要时不应接受"
fi
pass "openssl 返回无效摘要时拒绝"

if MLCLASH_PROBE_MODE=missing MLCLASH_PROBE_EXPECTED="$expected" PATH="$ROOT/utils" /bin/bash -c '
command() { return 127; }
. "$1"
mlclash_sha256_file "$2" >/dev/null
' runtime-probe "$ROOT/runtime_paths.sh" "$payload"; then
	fail "没有任何可用摘要工具时不应接受"
fi
pass "openssl 不可用且无其他工具时失败关闭"

cp "$ROOT/runtime_paths.sh" "$ROOT/runtime_paths_fallback.sh"
sed -i '' \
	-e "s#^MLCLASH_RUNTIME_TRUSTED_ROOT=.*\$#MLCLASH_RUNTIME_TRUSTED_ROOT=$ROOT/no-trusted#" \
	"$ROOT/runtime_paths_fallback.sh" 2>/dev/null ||
	sed -i \
		-e "s#^MLCLASH_RUNTIME_TRUSTED_ROOT=.*\$#MLCLASH_RUNTIME_TRUSTED_ROOT=$ROOT/no-trusted#" \
		"$ROOT/runtime_paths_fallback.sh"
mkdir -m 755 -p "$ROOT/no-exec" "$ROOT/fallback"
printf '#!/bin/sh\nexit 0\n' >"$ROOT/no-exec/iptables"
chmod 644 "$ROOT/no-exec/iptables"
printf '#!/bin/sh\nexit 0\n' >"$ROOT/fallback/iptables"
chmod 755 "$ROOT/fallback/iptables"
got=$(PATH="$ROOT/no-exec:$ROOT/fallback:$ROOT/utils" /bin/bash -c '
command() { return 127; }
. "$1"
mlclash_find_tool iptables
' runtime-probe "$ROOT/runtime_paths_fallback.sh") ||
	fail "PATH 回退未找到可执行 iptables"
[ "$got" = "$ROOT/fallback/iptables" ] || fail "PATH 回退选中了不可执行或错误的文件：$got"
pass "无绝对路径时按 IFS=: 搜索 PATH，并跳过无执行位文件"

echo "全部固件运行时工具探针通过（${passed} 项）"
