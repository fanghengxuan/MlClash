package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 本测试进程的子实例充当工作核，只有它监听配置中的控制端点。
func TestManagedCoreProcess(t *testing.T) {
	if os.Getenv("MLCLASH_TEST_MANAGED_CORE") != "1" {
		return
	}
	var dir, configPath string
	var validate bool
	for i, arg := range os.Args {
		switch arg {
		case "-t":
			validate = true
		case "-d":
			dir = os.Args[i+1]
		case "-f":
			configPath = os.Args[i+1]
		}
	}
	if validate {
		if filepath.Base(configPath) == "config.json" {
			if err := coreTestBarrier(dir, "validate-url"); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	if fileExists(filepath.Join(dir, "exit-before-ready")) {
		os.Exit(3)
	}
	var cfg struct {
		Addr   string `json:"external-controller"`
		Secret string `json:"secret"`
	}
	if err := readJSON(configPath, &cfg); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	appendCoreTestLog(t, dir, "starts.log")
	err = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if cfg.Secret != "" {
			want = "Bearer " + cfg.Secret
		}
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/version":
			if err := coreTestBarrier(dir, "ready-url"); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("{\"version\":\"managed-test\"}"))
		case "/configs":
			if r.Method == http.MethodPut {
				if err := coreTestBarrier(dir, "reload-url"); err != nil {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				appendCoreTestLog(t, dir, "reloads.log")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write([]byte("{}"))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	t.Fatal(err)
}

func coreTestBarrier(dir, name string) error {
	url, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(string(url))
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func appendCoreTestLog(t *testing.T, dir, name string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString("started\n"); err != nil {
		t.Error(err)
	}
}

func setupFakeEngine(t *testing.T) (*App, string) {
	t.Helper()
	t.Setenv("MLCLASH_NO_IPTABLES", "1")
	a := newBackendTestApp(t)
	a.settings.RulePreset = "proxy-all"
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a.mihomoPath = filepath.Join(a.dataDir, "mihomo-test")
	script := "#!/bin/sh\nexport MLCLASH_TEST_MANAGED_CORE=1\nexec '" +
		strings.ReplaceAll(testBinary, "'", "'\"'\"'") + "' -test.run=^TestManagedCoreProcess$ -- \"$@\"\n"
	if err := os.WriteFile(a.mihomoPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.engine.Stop(); err != nil {
			t.Errorf("测试工作核回收失败：%v", err)
		}
	})
	return a, filepath.Join(a.dataDir, "starts.log")
}

// 并发 Start 只能真正拉起一个进程：配置校验期间不能只靠 running 标志互斥。
func TestEngineConcurrentStartSingleProcess(t *testing.T) {
	a, startLog := setupFakeEngine(t)

	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- a.engine.Start()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发启动失败: %v", err)
		}
	}

	data, err := os.ReadFile(startLog)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "started"); n != 1 {
		t.Fatalf("并发 Start 拉起了 %d 个进程，期望 1 个", n)
	}
}

// Stop 后再 Start 必须恢复运行状态，且旧代际不会清掉新实例的规则。
func TestEngineStartStopStart(t *testing.T) {
	a, _ := setupFakeEngine(t)

	if err := a.engine.Start(); err != nil {
		t.Fatalf("首次启动失败: %v", err)
	}
	if !a.engine.Running() || !a.engine.Applied() {
		t.Fatal("启动后应为运行中且已应用规则")
	}

	if err := a.engine.Stop(); err != nil {
		t.Fatalf("停止失败: %v", err)
	}
	if a.engine.Running() || a.engine.Applied() {
		t.Fatal("停止后不应运行、规则应已清理")
	}

	if err := a.engine.Start(); err != nil {
		t.Fatalf("再次启动失败: %v", err)
	}
	if !a.engine.Running() || !a.engine.Applied() {
		t.Fatal("再次启动后应为运行中且已应用规则")
	}
}

func writeEngineFixture(t *testing.T, a *App, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(a.dataDir, name), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitEngineFixture(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("测试门槛未达到")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func engineTestResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("测试操作未完成")
		return nil
	}
}

func engineTestBarrier(t *testing.T, a *App, name string) (<-chan struct{}, func()) {
	t.Helper()
	entered, unblock := make(chan struct{}), make(chan struct{})
	var signal, release sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signal.Do(func() { close(entered) })
		<-unblock
		w.WriteHeader(http.StatusNoContent)
	}))
	releaseBarrier := func() { release.Do(func() { close(unblock) }) }
	t.Cleanup(server.Close)
	t.Cleanup(releaseBarrier)
	writeEngineFixture(t, a, name, server.URL)
	return entered, releaseBarrier
}

func TestEngineStopRevokesQueuedRequestsBeforeSpawn(t *testing.T) {
	a, starts := setupFakeEngine(t)
	a.settings.AutoStart = true
	enableTestEngineIntent(t, a)
	entered, release := engineTestBarrier(t, a, "validate-url")
	old := a.engine.ticket()
	start := make(chan error, 1)
	go func() { start <- a.engine.Start() }()
	if !waitClosed(entered, 4*time.Second) {
		t.Fatal("校验没有开始")
	}
	stop := make(chan error, 1)
	go func() { stop <- a.engine.Stop() }()
	waitEngineFixture(t, func() bool { return a.engine.ticket().duringStop })
	duringStop := a.engine.ticket()
	release()

	if err := engineTestResult(t, start); !errors.Is(err, errEngineRevoked) {
		t.Fatalf("旧 Start 应在 spawn 前取消：%v", err)
	}
	if err := engineTestResult(t, stop); err != nil {
		t.Fatal(err)
	}
	for _, ticket := range []engineTicket{old, duringStop} {
		for _, restart := range []bool{false, true} {
			if result, err := a.engine.runExplicitFor(ticket, restart); result != actionSkipped || err != nil {
				t.Fatalf("旧人工申请执行了动作：%v, %v", result, err)
			}
		}
	}
	if result, err := a.engine.bootFor(old); result != actionSkipped || err != nil {
		t.Fatalf("旧延迟自启执行了动作：%v, %v", result, err)
	}
	a.engine.recoverFor(old, time.Now())
	if fileExists(starts) || engineWanted(a.dataDir) || a.engine.RecoverState() != (recoveryState{}) {
		t.Fatal("旧申请启动了工作核、写标记或记入了恢复结果")
	}
}

func TestEngineReadinessAndReplayAdmission(t *testing.T) {
	a, _ := setupFakeEngine(t)
	entered, release := engineTestBarrier(t, a, "ready-url")
	start := make(chan error, 1)
	go func() { start <- a.engine.Start() }()
	if !waitClosed(entered, 4*time.Second) {
		t.Fatal("未开始就绪探测")
	}
	ticket := a.engine.ticket()
	if !a.engine.Running() || engineWanted(a.dataDir) || a.engine.Applied() || a.engine.maintenanceTarget() != nil {
		t.Fatal("起核期间只能公开进程存活")
	}
	stop := make(chan error, 1)
	go func() { stop <- a.engine.Stop() }()
	waitEngineFixture(t, func() bool { return a.engine.ticket().duringStop })
	release()
	if err := engineTestResult(t, start); !errors.Is(err, errEngineRevoked) {
		t.Fatalf("未就绪启动应取消：%v", err)
	}
	if err := engineTestResult(t, stop); err != nil {
		t.Fatal(err)
	}
	if result, err := a.engine.applyIptablesFor(ticket); result != actionSkipped || err != nil {
		t.Fatalf("旧规则申请应跳过：%v, %v", result, err)
	}
	rec := httptest.NewRecorder()
	a.handleIptablesApply(rec, httptest.NewRequest(http.MethodPost, "/api/iptables/apply", nil))
	if rec.Code != http.StatusOK || a.engine.Applied() || a.engine.LastApply() != 0 {
		t.Fatalf("停机 nat-start 应保持空操作：HTTP %d", rec.Code)
	}
}

func TestEngineBootRechecksAutoStartBeforeSpawn(t *testing.T) {
	a, starts := setupFakeEngine(t)
	a.settings.AutoStart = true
	enableTestEngineIntent(t, a)
	entered, release := engineTestBarrier(t, a, "validate-url")
	ticket := a.engine.ticket()
	boot := make(chan error, 1)
	go func() {
		result, err := a.engine.bootFor(ticket)
		if err == nil && result != actionSkipped {
			err = fmt.Errorf("关闭 AutoStart 后自启返回 %v", result)
		}
		boot <- err
	}()
	if !waitClosed(entered, 4*time.Second) {
		t.Fatal("校验没有开始")
	}
	a.mu.Lock()
	a.settings.AutoStart = false
	a.mu.Unlock()
	release()
	if err := engineTestResult(t, boot); err != nil {
		t.Fatal(err)
	}
	if fileExists(starts) || !engineWanted(a.dataDir) || a.engine.RecoverState() != (recoveryState{}) {
		t.Fatal("跳过自启应保留原标记和恢复记录")
	}
}

func TestEngineAlreadyListeningAndEarlyExit(t *testing.T) {
	t.Run("端点已有监听", func(t *testing.T) {
		a, starts := setupFakeEngine(t)
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", a.settings.APIPort))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		if err := a.engine.Start(); err == nil || !strings.Contains(err.Error(), "端点已被占用") {
			t.Fatalf("应拒绝端点冲突：%v", err)
		}
		if fileExists(starts) || engineWanted(a.dataDir) {
			t.Fatal("端点冲突后创建了工作核或标记")
		}
	})
	t.Run("就绪前退出", func(t *testing.T) {
		a, _ := setupFakeEngine(t)
		writeEngineFixture(t, a, "exit-before-ready", "")
		if err := a.engine.Start(); err == nil {
			t.Fatal("未就绪退出应返回失败")
		}
		if a.engine.Running() || a.engine.core != nil || engineWanted(a.dataDir) {
			t.Fatal("未就绪退出留下了运行状态或标记")
		}
	})
}

func TestEngineMarkerWriteFailureReapsCore(t *testing.T) {
	a, starts := setupFakeEngine(t)
	marker := filepath.Join(a.dataDir, "enabled")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.handleEngineStart(rec, httptest.NewRequest(http.MethodPost, "/api/engine/start", nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "保存内核运行标记失败") {
		t.Fatalf("标记写入失败应通过 HTTP 500 返回：%d %s", rec.Code, rec.Body)
	}
	if !fileExists(starts) || a.engine.Running() || a.engine.core != nil || a.engine.Applied() {
		t.Fatal("标记失败没有回收本次实际启动的工作核")
	}
}

func TestEngineStopMarkerFailureSuppressesRecoveryAndCanRetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("此测试依赖目录权限限制")
	}
	a, _ := setupFakeEngine(t)
	a.settings.AutoStart = true
	if err := a.engine.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(a.dataDir, 0o700)
	rec := httptest.NewRecorder()
	a.handleEngineStop(rec, httptest.NewRequest(http.MethodPost, "/api/engine/stop", nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "删除内核运行标记失败") {
		t.Fatalf("标记删除失败应通过 HTTP 500 返回：%d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	a.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if !strings.Contains(rec.Body.String(), `"wanted":true`) || a.engine.Running() {
		t.Fatalf("wanted 应继续报告磁盘标记：%s", rec.Body)
	}
	a.engine.maybeAutoRecover(time.Now())
	if st := a.engine.RecoverState(); st != (recoveryState{}) {
		t.Fatalf("进程内停止应禁用恢复：%+v", st)
	}
	if err := os.Chmod(a.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.engine.Stop(); err != nil || engineWanted(a.dataDir) {
		t.Fatalf("重复停止应重试删除标记：%v", err)
	}
}

func TestEngineUnconfirmedWaitRetainsHandle(t *testing.T) {
	a, _ := setupFakeEngine(t)
	e := a.engine
	core := &workingCore{cmd: &exec.Cmd{}, done: make(chan struct{}), ready: true}
	e.core, e.wanted, e.running = core, true, true
	e.life.Lock()
	err := e.stopCoreLocked(0, 0)
	e.life.Unlock()
	if !errors.Is(err, errCoreReaping) || e.core != core || !e.Running() {
		t.Fatalf("未确认退出必须保留原句柄：%v", err)
	}
	if err := e.Start(); !errors.Is(err, errCoreReaping) {
		t.Fatalf("待回收时应拒绝再次启动：%v", err)
	}
	if result, err := e.applyIptablesFor(e.ticket()); result != actionSkipped || err != nil {
		t.Fatalf("待回收时应跳过规则写入：%v, %v", result, err)
	}
	close(core.done)
	if err := e.Stop(); err != nil || e.core != nil || e.Running() {
		t.Fatalf("确认 Wait 后重复 Stop 应完成：%v", err)
	}
}

func TestEngineOldCallbacksAndRequestsKeepNewCore(t *testing.T) {
	a, _ := setupFakeEngine(t)
	e := a.engine
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	old := e.ticket()
	oldCore, target := e.core, e.maintenanceTarget()
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	current := e.core
	e.coreExited(old.gen, oldCore)
	if e.core != current || !e.Running() || !e.Applied() || e.lastErr != "" {
		t.Fatal("旧退出回调修改了新工作核的状态、规则或诊断")
	}
	if result, err := e.reloadFor(old, false); result != actionSkipped || err != nil {
		t.Fatalf("旧重载应跳过：%v, %v", result, err)
	}
	if result, _, err := e.restartForMaintenance(target); result != actionSkipped || err != nil || e.core != current {
		t.Fatalf("旧维护申请应跳过：%v, %v", result, err)
	}
	if result, _, err := e.restartForMaintenance(e.maintenanceTarget()); result != actionCompleted || err != nil || e.core == current {
		t.Fatalf("同代维护申请应完成重启：%v, %v", result, err)
	}
}

func TestEngineImplicitAndExplicitReload(t *testing.T) {
	a, _ := setupFakeEngine(t)
	a.subs = []Sub{{ID: "test", Enabled: true, Name: "local"}}
	writeEngineFixture(t, a, "providers/test.json", `{"proxies":[]}`)
	writeEngineFixture(t, a, "config.json", "old cache")
	e := a.engine
	if err := a.appReload(e.ticket()); err != nil {
		t.Fatal(err)
	}
	initial, err := os.ReadFile(a.configPath())
	if err != nil || !bytes.Equal(initial, []byte("old cache")) {
		t.Fatalf("停机隐式申请改写了公共配置：%s, %v", initial, err)
	}
	if err := e.Reload(); err != nil {
		t.Fatal(err)
	}
	generated, err := os.ReadFile(a.configPath())
	if err != nil || !bytes.Contains(generated, []byte("external-controller")) {
		t.Fatalf("停机显式 Reload 应构建完整配置：%s, %v", generated, err)
	}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	a.settings.Mode = "direct"
	entered, release := engineTestBarrier(t, a, "reload-url")
	reload := make(chan error, 1)
	go func() {
		result, err := e.reloadFor(e.ticket(), false)
		if err == nil && result != actionCompleted {
			err = fmt.Errorf("同代在途重载返回 %v", result)
		}
		reload <- err
	}()
	if !waitClosed(entered, 4*time.Second) {
		t.Fatal("同代重载未发出 PUT /configs")
	}
	stop := make(chan error, 1)
	go func() { stop <- e.Stop() }()
	waitEngineFixture(t, func() bool { return e.ticket().duringStop })
	select {
	case err := <-stop:
		t.Fatalf("内核重载仍在途，Stop 提前返回：%v", err)
	default:
	}
	release()
	if err := engineTestResult(t, reload); err != nil {
		t.Fatal(err)
	}
	if err := engineTestResult(t, stop); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(a.dataDir, "reloads.log")) || e.Running() || e.Applied() {
		t.Fatal("在途请求完成后应由 Stop 回收工作核和转发状态")
	}
}

func TestEngineCompletedRecoveryAfterManagedExit(t *testing.T) {
	a, _ := setupFakeEngine(t)
	a.settings.AutoStart = true
	e := a.engine
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	old := e.core
	if err := old.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitEngineFixture(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.core == nil
	})
	if !engineWanted(a.dataDir) {
		t.Fatal("意外退出应保留运行标记")
	}
	now := time.Now()
	e.maybeAutoRecover(now)
	if st := e.RecoverState(); st != (recoveryState{Recovered: now.Unix()}) || e.core == old || !e.Running() {
		t.Fatalf("只有实际恢复的新工作核应记录 recovered：%+v", st)
	}
}

func TestEngineScheduledSkipAndFailureKeepDistinctRecords(t *testing.T) {
	a, _ := setupFakeEngine(t)
	a.settings.AutoStart = false
	a.settings.AutoRestart = true
	a.settings.RestartAt = "00:00"
	e := a.engine
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	ticket := e.ticket()
	now := time.Now()
	plan := a.scheduledRestartDue(now)
	a.settings.AutoRestart = false
	a.performScheduledRestart(ticket, plan)
	if !e.Running() || fileExists(a.restartStatePath()) || !a.restartCooldown.IsZero() {
		t.Fatal("开关变化导致的跳过不应修改工作核或记账")
	}
	a.settings.AutoRestart = true
	if err := os.Remove(a.mihomoPath); err != nil {
		t.Fatal(err)
	}
	a.performScheduledRestart(ticket, plan)
	var state restartState
	if err := readJSON(a.restartStatePath(), &state); err != nil {
		t.Fatal(err)
	}
	if state.LastDailyDate != now.Format("2006-01-02") || state.LastRestartAt != 0 ||
		a.restartCooldown.Before(now.Add(restartFailedCooldown)) || !engineWanted(a.dataDir) || e.Running() {
		t.Fatalf("实际失败应记日和冷却，保留原运行意图：%+v", state)
	}
}

func TestEngineShutdownClosesOnlyLocalAdmission(t *testing.T) {
	a, _ := setupFakeEngine(t)
	if err := a.engine.Start(); err != nil {
		t.Fatal(err)
	}
	if err := a.engine.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := a.engine.Start(); !errors.Is(err, errEngineRevoked) || !engineWanted(a.dataDir) || a.engine.Running() {
		t.Fatalf("Shutdown 应回收工作核、保留标记并关闭此次面板准入：%v", err)
	}
}
