#!/bin/sh
# MlClash 控制脚本（Asuswrt-Merlin / gnuton，无软件中心）
# 用法：ctl.sh {start|stop|restart|status|prepare|reapply}
#
# 面板自己负责内核启停与 iptables；本脚本只做进程托管和兜底清理。
# MLCLASH_ROOT 仅用于测试（假根目录），路由器上不要设置。

ROOT=${MLCLASH_ROOT:-}
BASE=$ROOT/jffs/mlclash
BIN=$BASE/bin
DATA=$BASE/data
LOG=$DATA/logs/panel.log
PID=$DATA/panel.pid
WATCH=$DATA/panel-watchdog.pid
PORT=${MLCLASH_PORT:-9380}
PANEL=$BIN/mlclash-panel
CORE=$BIN/mihomo
RT=${MLCLASH_RUNTIME_DIR:-/tmp/mlclash}
OLD_RT=${MLCLASH_OLD_RUNTIME_DIR:-/tmp/mihomo}
[ -r "$BASE/scripts/runtime_paths.sh" ] || {
	echo "缺少固件运行时工具库：$BASE/scripts/runtime_paths.sh" >&2
	exit 1
}
. "$BASE/scripts/runtime_paths.sh"

mm_log() { echo "【$(date '+%Y-%m-%d %H:%M:%S')】: $*"; }

panel_running() {
	[ -f "$PID" ] || return 1
	p=$(cat "$PID" 2>/dev/null)
	[ -n "$p" ] || return 1
	kill -0 "$p" 2>/dev/null || return 1
	# pid 可能被复用：在路由器上再用 cmdline 确认确实是我们的面板
	if [ -r "/proc/$p/cmdline" ]; then
		cmd=$(tr '\0' ' ' <"/proc/$p/cmdline" 2>/dev/null)
		case "$cmd" in
			*"$PANEL"*) return 0 ;;
			*) return 1 ;;
		esac
	fi
	return 0
}

# 日志与内核备份放 /tmp，避免在 jffs 上占 10MB 级别的空间。
# 旧目录会先复制到 /tmp 再删除；复制失败则保留原目录，不丢数据。
# 同时把 2.x 的 /tmp/mihomo 迁移到 /tmp/mlclash。
ensure_runtime_dirs() {
	mkdir -p "$RT/logs" "$RT/kernel" "$DATA/rules" "$DATA/providers"
	for d in logs kernel; do
		if [ -d "$OLD_RT/$d" ] && [ ! -e "$RT/$d" ]; then
			if ! mv "$OLD_RT/$d" "$RT/$d" 2>/dev/null; then
				cp -R "$OLD_RT/$d/." "$RT/$d/" 2>/dev/null && rm -rf "$OLD_RT/$d"
			fi
		fi
		if [ -e "$DATA/$d" ] && [ ! -L "$DATA/$d" ]; then
			if cp -R "$DATA/$d/." "$RT/$d/" 2>/dev/null; then
				rm -rf "$DATA/$d"
			else
				mm_log "警告：$DATA/$d 迁移到 /tmp 失败，继续使用 jffs"
				continue
			fi
		fi
		ln -sfn "$RT/$d" "$DATA/$d"
	done
	rmdir "$OLD_RT" 2>/dev/null
}

find_pid_by_path() {
	want=$1
	for d in /proc/[0-9]*; do
		[ -r "$d/cmdline" ] || continue
		cmd=$(tr '\0' ' ' <"$d/cmdline" 2>/dev/null)
		# 必须匹配完整路径 + 空格，避免把 mlclash-panel 当成 mihomo
		case "$cmd" in
			"$want" | "$want "*) echo "${d#/proc/}"; return 0 ;;
		esac
	done
	return 1
}

start_panel() {
	ensure_runtime_dirs
	if panel_running; then
		return 0
	fi
	rm -f "$PID"
	nohup_bin=$(mlclash_find_tool nohup) || nohup_bin=
	if [ -n "$nohup_bin" ]; then
		MLCLASH_MIHOMO="$CORE" "$nohup_bin" "$PANEL" -listen ":$PORT" -data "$DATA" >>"$LOG" 2>&1 &
	else
		MLCLASH_MIHOMO="$CORE" "$PANEL" -listen ":$PORT" -data "$DATA" >>"$LOG" 2>&1 &
	fi
	echo $! >"$PID"
	sleep 1
	panel_running
}

start_watchdog() {
	if [ -f "$WATCH" ] && kill -0 "$(cat "$WATCH" 2>/dev/null)" 2>/dev/null; then
		return 0
	fi
	(
		while true; do
			sleep 60
			panel_running || start_panel
		done
	) &
	echo $! >"$WATCH"
}

stop_watchdog() {
	if [ -f "$WATCH" ]; then
		wp=$(cat "$WATCH" 2>/dev/null)
		[ -n "$wp" ] && kill "$wp" 2>/dev/null
		rm -f "$WATCH"
	fi
}

clear_iptables() {
	ipt=$(mlclash_find_tool iptables) || ipt=
	ipt6=$(mlclash_find_tool ip6tables) || ipt6=
	[ -n "$ipt" ] || [ -n "$ipt6" ] || return 0
	lanif=$(nvram get lan_ifname 2>/dev/null)
	[ -n "$lanif" ] || lanif=br0
	# 同时清理 3.0 的 MLCLASH* 与 2.x 的 MIHOMO* 链
	if [ -n "$ipt" ]; then
	for chain in MLCLASH MIHOMO; do
		i=0
		while [ "$i" -lt 5 ]; do
			"$ipt" -t nat -D PREROUTING -i "$lanif" -j "$chain" 2>/dev/null || break
			i=$((i + 1))
		done
		"$ipt" -t nat -F "$chain" 2>/dev/null
		"$ipt" -t nat -X "$chain" 2>/dev/null
	done
	for chain in MLCLASH_OUT MIHOMO_OUT; do
		i=0
		while [ "$i" -lt 5 ]; do
			"$ipt" -t nat -D OUTPUT -j "$chain" 2>/dev/null || break
			i=$((i + 1))
		done
		"$ipt" -t nat -F "$chain" 2>/dev/null
		"$ipt" -t nat -X "$chain" 2>/dev/null
	done
	"$ipt" -D FORWARD -p udp --dport 443 -j REJECT 2>/dev/null
	i=0
	while [ "$i" -lt 3 ]; do
		"$ipt" -t mangle -D FORWARD -p tcp --tcp-flags SYN,RST SYN -j TCPMSS --clamp-mss-to-pmtu 2>/dev/null || break
		i=$((i + 1))
	done
	fi
	if [ -n "$ipt6" ]; then
		for chain in MLCLASH6 MLCLASH6_OUT; do
			i=0
			while [ "$i" -lt 5 ]; do
				if [ "$chain" = "MLCLASH6" ]; then
					"$ipt6" -t nat -D PREROUTING -i "$lanif" -j "$chain" 2>/dev/null || break
				else
					"$ipt6" -t nat -D OUTPUT -j "$chain" 2>/dev/null || break
				fi
				i=$((i + 1))
			done
			"$ipt6" -t nat -F "$chain" 2>/dev/null
			"$ipt6" -t nat -X "$chain" 2>/dev/null
		done
		for i in 1 2 3 4 5; do
			"$ipt6" -D FORWARD -p udp --dport 443 -j REJECT 2>/dev/null || break
		done
		for i in 1 2 3; do
			"$ipt6" -t mangle -D FORWARD -p tcp --tcp-flags SYN,RST SYN -j TCPMSS --clamp-mss-to-pmtu 2>/dev/null || break
		done
	fi
}

stop_all() {
	stop_watchdog
	if panel_running; then
		p=$(cat "$PID" 2>/dev/null)
		kill -TERM "$p" 2>/dev/null
		i=0
		while [ "$i" -lt 10 ] && kill -0 "$p" 2>/dev/null; do
			sleep 1
			i=$((i + 1))
		done
		kill -9 "$p" 2>/dev/null
	fi
	# 面板异常退出时可能留下内核进程，按安装路径精确回收
	i=0
	while [ "$i" -lt 3 ]; do
		cp=$(find_pid_by_path "$CORE")
		[ -n "$cp" ] || break
		kill -TERM "$cp" 2>/dev/null
		sleep 1
		i=$((i + 1))
	done
	rm -f "$PID"
	clear_iptables
}

case "${1:-}" in
	start)
		[ -x "$PANEL" ] || { mm_log "找不到面板：$PANEL"; exit 1; }
		if start_panel; then
			start_watchdog
			mm_log "面板已启动：http://<路由器IP>:$PORT"
		else
			mm_log "面板启动失败，查看 $LOG"
			exit 1
		fi
		;;
	stop)
		stop_all
		mm_log "已停止"
		;;
	restart)
		stop_all
		sleep 1
		"$0" start
		;;
	prepare)
		# 安装/升级前调用：把 logs/kernel 迁到 /tmp，释放 jffs
		ensure_runtime_dirs
		;;
	reapply)
		# 供 nat-start 钩子调用：面板没在跑就什么都不做
		panel_running || exit 0
		url="http://127.0.0.1:$PORT/api/iptables/apply"
		curl_bin=$(mlclash_find_tool curl) || curl_bin=
		wget_bin=$(mlclash_find_tool wget) || wget_bin=
		if [ -n "$curl_bin" ]; then
			"$curl_bin" -fsS -m 3 -X POST "$url" >/dev/null 2>&1 || true
		elif [ -n "$wget_bin" ]; then
			"$wget_bin" -q -T 3 -O /dev/null --post-data='' "$url" >/dev/null 2>&1 || true
		fi
		;;
	status)
		if panel_running; then
			echo "panel: running (pid $(cat "$PID"))"
		else
			echo "panel: stopped"
		fi
		cp=$(find_pid_by_path "$CORE")
		[ -n "$cp" ] && echo "core:  running (pid $cp)" || echo "core:  stopped"
		[ -f "$DATA/enabled" ] && echo "enabled: yes" || echo "enabled: no"
		;;
	*)
		echo "用法：$0 {start|stop|restart|status|prepare|reapply}"
		exit 2
		;;
esac
