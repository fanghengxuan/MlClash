#!/bin/sh
# 固件运行时工具探测与 SHA-256 计算。
#
# BusyBox 1.25.1 的 ash 可以没有 `command` 内建，因此这里只用 test、case、
# IFS 和文件可执行位。已登记的固件绝对路径优先；均不存在时才搜索 PATH 中的
# 绝对目录。MLCLASH_RUNTIME_TRUSTED_ROOT 只供测试替换可信根，始终由本文件重置。

MLCLASH_RUNTIME_TRUSTED_ROOT=

mlclash_find_tool() {
	_mlc_name=$1
	case "$_mlc_name" in
		""|*[!A-Za-z0-9_.-]*) return 1 ;;
	esac
	_mlc_prefix=$MLCLASH_RUNTIME_TRUSTED_ROOT
	set --
	case "$_mlc_name" in
		sha256sum)
			set -- \
				"$_mlc_prefix/bin/sha256sum" \
				"$_mlc_prefix/usr/bin/sha256sum" \
				"$_mlc_prefix/sbin/sha256sum" \
				"$_mlc_prefix/usr/sbin/sha256sum" \
				"$_mlc_prefix/usr/local/bin/sha256sum" \
				"$_mlc_prefix/opt/bin/sha256sum" \
				"$_mlc_prefix/opt/sbin/sha256sum" \
				"$_mlc_prefix/opt/usr/bin/sha256sum" \
				"$_mlc_prefix/opt/usr/sbin/sha256sum"
			;;
		openssl)
			set -- \
				"$_mlc_prefix/usr/sbin/openssl" \
				"$_mlc_prefix/bin/openssl" \
				"$_mlc_prefix/usr/bin/openssl" \
				"$_mlc_prefix/sbin/openssl" \
				"$_mlc_prefix/opt/usr/sbin/openssl" \
				"$_mlc_prefix/opt/usr/bin/openssl" \
				"$_mlc_prefix/opt/sbin/openssl" \
				"$_mlc_prefix/opt/bin/openssl"
			;;
		busybox)
			set -- \
				"$_mlc_prefix/bin/busybox" \
				"$_mlc_prefix/usr/bin/busybox" \
				"$_mlc_prefix/sbin/busybox" \
				"$_mlc_prefix/usr/sbin/busybox" \
				"$_mlc_prefix/opt/bin/busybox" \
				"$_mlc_prefix/opt/usr/bin/busybox"
			;;
		shasum)
			set -- \
				"$_mlc_prefix/usr/bin/shasum" \
				"$_mlc_prefix/bin/shasum" \
				"$_mlc_prefix/usr/local/bin/shasum"
			;;
		iptables)
			set -- \
				"$_mlc_prefix/usr/sbin/iptables" \
				"$_mlc_prefix/sbin/iptables" \
				"$_mlc_prefix/usr/bin/iptables" \
				"$_mlc_prefix/bin/iptables" \
				"$_mlc_prefix/opt/usr/sbin/iptables" \
				"$_mlc_prefix/opt/sbin/iptables"
			;;
		ip6tables)
			set -- \
				"$_mlc_prefix/usr/sbin/ip6tables" \
				"$_mlc_prefix/sbin/ip6tables" \
				"$_mlc_prefix/usr/bin/ip6tables" \
				"$_mlc_prefix/bin/ip6tables" \
				"$_mlc_prefix/opt/usr/sbin/ip6tables" \
				"$_mlc_prefix/opt/sbin/ip6tables"
			;;
		nohup)
			set -- \
				"$_mlc_prefix/usr/bin/nohup" \
				"$_mlc_prefix/bin/nohup" \
				"$_mlc_prefix/usr/sbin/nohup" \
				"$_mlc_prefix/sbin/nohup" \
				"$_mlc_prefix/opt/usr/bin/nohup" \
				"$_mlc_prefix/opt/bin/nohup"
			;;
		curl)
			set -- \
				"$_mlc_prefix/usr/sbin/curl" \
				"$_mlc_prefix/usr/bin/curl" \
				"$_mlc_prefix/bin/curl" \
				"$_mlc_prefix/sbin/curl" \
				"$_mlc_prefix/opt/usr/bin/curl" \
				"$_mlc_prefix/opt/bin/curl"
			;;
		wget)
			set -- \
				"$_mlc_prefix/usr/sbin/wget" \
				"$_mlc_prefix/usr/bin/wget" \
				"$_mlc_prefix/bin/wget" \
				"$_mlc_prefix/sbin/wget" \
				"$_mlc_prefix/opt/usr/bin/wget" \
				"$_mlc_prefix/opt/bin/wget"
			;;
		dbus)
			set -- \
				"$_mlc_prefix/koolshare/bin/dbus" \
				"$_mlc_prefix/jffs/koolshare/bin/dbus" \
				"$_mlc_prefix/usr/bin/dbus" \
				"$_mlc_prefix/usr/sbin/dbus" \
				"$_mlc_prefix/bin/dbus" \
				"$_mlc_prefix/sbin/dbus"
			;;
	esac
	for _mlc_path do
		if [ -f "$_mlc_path" ] && [ -x "$_mlc_path" ]; then
			printf '%s\n' "$_mlc_path"
			return 0
		fi
	done

	case $- in
		*f) _mlc_restore_glob=0 ;;
		*) _mlc_restore_glob=1; set -f ;;
	esac
	_mlc_old_ifs=$IFS
	IFS=:
	for _mlc_dir in ${PATH:-/bin:/usr/bin}; do
		case "$_mlc_dir" in
			/*) ;;
			*) continue ;;
		esac
		_mlc_path=$_mlc_dir/$_mlc_name
		if [ -f "$_mlc_path" ] && [ -x "$_mlc_path" ]; then
			IFS=$_mlc_old_ifs
			[ "$_mlc_restore_glob" = "0" ] || set +f
			printf '%s\n' "$_mlc_path"
			return 0
		fi
	done
	IFS=$_mlc_old_ifs
	[ "$_mlc_restore_glob" = "0" ] || set +f
	return 1
}

mlclash_valid_sha256() {
	[ "${#1}" -eq 64 ] || return 1
	case "$1" in
		*[!0-9a-fA-F]*) return 1 ;;
	esac
}

mlclash_sha256_file() {
	_mlc_file=$1
	[ -f "$_mlc_file" ] && [ -r "$_mlc_file" ] || return 1
	_mlc_hash=

	_mlc_tool=$(mlclash_find_tool sha256sum) || _mlc_tool=
	if [ -n "$_mlc_tool" ]; then
		_mlc_hash=$("$_mlc_tool" "$_mlc_file" 2>/dev/null | awk 'NR==1 {print $1}')
	fi
	if ! mlclash_valid_sha256 "$_mlc_hash"; then
		_mlc_hash=
		_mlc_tool=$(mlclash_find_tool openssl) || _mlc_tool=
		if [ -n "$_mlc_tool" ]; then
			_mlc_hash=$("$_mlc_tool" dgst -sha256 "$_mlc_file" 2>/dev/null | awk 'NR==1 {print $NF}')
		fi
	fi
	if ! mlclash_valid_sha256 "$_mlc_hash"; then
		_mlc_hash=
		_mlc_tool=$(mlclash_find_tool busybox) || _mlc_tool=
		if [ -n "$_mlc_tool" ] &&
			"$_mlc_tool" --list 2>/dev/null | grep -qx sha256sum; then
			_mlc_hash=$("$_mlc_tool" sha256sum "$_mlc_file" 2>/dev/null | awk 'NR==1 {print $1}')
		fi
	fi
	if ! mlclash_valid_sha256 "$_mlc_hash"; then
		_mlc_hash=
		_mlc_tool=$(mlclash_find_tool shasum) || _mlc_tool=
		if [ -n "$_mlc_tool" ]; then
			_mlc_hash=$("$_mlc_tool" -a 256 "$_mlc_file" 2>/dev/null | awk 'NR==1 {print $1}')
		fi
	fi
	mlclash_valid_sha256 "$_mlc_hash" || return 1
	printf '%s\n' "$_mlc_hash" | tr 'A-F' 'a-f'
}
