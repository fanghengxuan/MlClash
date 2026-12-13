package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 用户主动停过（没有 enabled 标记）时，看门狗不该把内核拉起来
func TestAutoRecoverSkippedWhenUserStopped(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.AutoStart = true
	a.engine.maybeAutoRecover(time.Now())

	if st := a.engine.RecoverState(); st.Attempts != 0 {
		t.Fatalf("不该尝试恢复，实际 attempts=%d", st.Attempts)
	}
	if a.engine.Running() {
		t.Fatal("不该把内核拉起来")
	}
	t.Log("✓ 手动停止后不会被复活")
}

// 关掉「开机自启」后也不做自动恢复（用户明确不想要它常驻）
func TestAutoRecoverSkippedWhenAutoStartDisabled(t *testing.T) {
	a := newBackendTestApp(t)
	enableTestEngineIntent(t, a)
	a.settings.AutoStart = false
	a.engine.maybeAutoRecover(time.Now())
	if st := a.engine.RecoverState(); st.Attempts != 0 {
		t.Fatalf("关了自启不该恢复，实际 attempts=%d", st.Attempts)
	}
	t.Log("✓ 关闭自启后不自动恢复")
}

// 期望运行却没在跑：尝试恢复，失败后记录错误并按退避推迟下次
func TestAutoRecoverAttemptsAndBackoff(t *testing.T) {
	a := newBackendTestApp(t)
	enableTestEngineIntent(t, a)
	a.settings.AutoStart = true
	// 保留已有运行意图，但没有安装内核。
	if result, err := a.engine.bootFor(a.engine.ticket()); result != actionFailed || err == nil || !strings.Contains(err.Error(), "找不到 mihomo 内核") {
		t.Fatalf("首次自启应因内核缺失而失败：%v, %v", result, err)
	}
	if !engineWanted(a.dataDir) {
		t.Fatal("首次自启失败应保留原始标记")
	}
	now := time.Now()
	for i, minutes := range []int{1, 2, 5, 10, 30, 30} {
		a.engine.maybeAutoRecover(now)
		state := a.engine.RecoverState()
		if !strings.Contains(state.LastErr, "找不到 mihomo 内核") {
			t.Fatalf("第 %d 次尝试应记录内核缺失错误：%q", i+1, state.LastErr)
		}
		if state.Attempts != i+1 || state.Recovered != 0 ||
			state.NextAt != now.Add(time.Duration(minutes)*time.Minute).Unix() {
			t.Fatalf("第 %d 次失败未按 %d 分钟退避：%+v", i+1, minutes, state)
		}
		now = now.Add(time.Duration(minutes) * time.Minute)
		a.engine.maybeAutoRecover(now.Add(-time.Second))
		if a.engine.RecoverState() != state {
			t.Fatal("冷却期内不应改写恢复记录")
		}
	}
}

func enableTestEngineIntent(t *testing.T, a *App) {
	t.Helper()
	if err := setEngineWanted(a.dataDir, true); err != nil {
		t.Fatal(err)
	}
	a.engine = NewEngine(a)
}

// enabled 标记的读写要能持久化（面板重启后据此决定是否自启）
func TestEngineWantedMarker(t *testing.T) {
	dir := t.TempDir()
	if engineWanted(dir) {
		t.Fatal("初始不应有标记")
	}
	if err := setEngineWanted(dir, true); err != nil {
		t.Fatal(err)
	}
	if !engineWanted(dir) {
		t.Fatal("写入后应读到标记")
	}
	if _, err := os.Stat(filepath.Join(dir, "enabled")); err != nil {
		t.Fatalf("标记文件不存在：%v", err)
	}
	if err := setEngineWanted(dir, false); err != nil {
		t.Fatal(err)
	}
	if engineWanted(dir) {
		t.Fatal("清除后不应再读到标记")
	}
	t.Log("✓ enabled 标记读写正确")
}

// 重启失败不能丢掉「期望运行」标记，否则再也不会被拉起
func TestRestartKeepsWantedOnFailure(t *testing.T) {
	t.Setenv("MLCLASH_NO_IPTABLES", "1")
	a := newBackendTestApp(t)
	enableTestEngineIntent(t, a)

	if err := a.engine.Restart(); err == nil || !strings.Contains(err.Error(), "找不到 mihomo 内核") {
		t.Fatalf("重启应因内核缺失而失败：%v", err)
	}
	if !engineWanted(a.dataDir) {
		t.Fatal("重启失败后仍应保留运行意图（enabled 标记）")
	}
	if a.engine.Running() {
		t.Fatal("重启失败后不该处于运行状态")
	}
	t.Log("✓ 重启失败仍保留运行意图，看门狗可以继续拉起")
}
