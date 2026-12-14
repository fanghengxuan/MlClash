package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEngineScheduledRestartAfterPlanChange(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "stopped"} {
		t.Run(outcome, func(t *testing.T) {
			a, starts := setupFakeEngine(t)
			e := a.engine
			a.settings.AutoStart = false
			a.settings.AutoRestart = true
			a.settings.RestartAt = "00:00"
			if err := e.Start(); err != nil {
				t.Fatal(err)
			}
			old := e.ticket()
			if err := os.Remove(filepath.Join(a.dataDir, ".config.stamp")); err != nil {
				t.Fatal(err)
			}
			entered, release := engineTestBarrier(t, a, "validate-url")
			now := time.Now()
			plan := a.scheduledRestartDue(now)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				a.performScheduledRestart(old, plan)
			}()
			if !waitClosed(entered, 4*time.Second) || e.Running() {
				t.Fatal("应先停止旧核，再进入新核校验")
			}
			a.mu.Lock()
			a.settings.AutoRestart = false
			a.settings.RestartAt = "23:59"
			a.mu.Unlock()
			var stop chan error
			switch outcome {
			case "failed":
				writeEngineFixture(t, a, "exit-before-ready", "")
			case "stopped":
				stop = make(chan error, 1)
				go func() { stop <- e.Stop() }()
				waitEngineFixture(t, func() bool { return e.ticket().duringStop })
			}
			release()
			if !waitClosed(finished, 5*time.Second) {
				t.Fatal("定时重启未完成")
			}
			if stop != nil {
				if err := engineTestResult(t, stop); err != nil {
					t.Fatal(err)
				}
			}
			var state restartState
			if err := readJSON(a.restartStatePath(), &state); err != nil {
				t.Fatal(err)
			}
			if state.LastDailyDate != now.Format("2006-01-02") {
				t.Fatalf("已接管的定时动作应记日：%+v", state)
			}
			n := countFixtureLines(t, starts, "started")
			switch outcome {
			case "completed":
				if n != 2 || !e.Running() || !engineWanted(a.dataDir) || state.LastRestartAt == 0 || !a.restartCooldown.IsZero() {
					t.Fatalf("已接管的重启应独立于 AutoStart 和新计划完成：%+v，启动次数 %d", state, n)
				}
			case "failed":
				if e.Running() || !engineWanted(a.dataDir) || state.LastRestartAt != 0 ||
					a.restartCooldown.Before(now.Add(restartFailedCooldown)) || e.ticket().gen != old.gen+1 {
					t.Fatalf("实际失败应记冷却但保留原运行意图：%+v", state)
				}
			case "stopped":
				if n != 1 || e.Running() || engineWanted(a.dataDir) || state.LastRestartAt != 0 ||
					!a.restartCooldown.IsZero() || e.ticket().gen != old.gen {
					t.Fatalf("人工 Stop 应中断启动并保留实际接管记录：%+v，启动次数 %d", state, n)
				}
			}
		})
	}
}

func TestEngineStartHTTPUsesPanelController(t *testing.T) {
	for _, mismatch := range []string{"none", "port", "secret"} {
		t.Run(mismatch, func(t *testing.T) {
			a, starts := setupFakeEngine(t)
			if mismatch == "secret" {
				enableTestEngineIntent(t, a)
				a.settings.ClashSecret = "restored-test-secret"
			}
			if mismatch == "port" {
				a.settings.APIPort = freePort(t)
			}
			rec := httptest.NewRecorder()
			a.handleEngineStart(rec, httptest.NewRequest(http.MethodPost, "/api/engine/start", nil))
			if mismatch == "none" {
				if version, err := a.clash.Version(); rec.Code != http.StatusOK || version != "managed-test" || err != nil {
					t.Fatalf("面板常驻客户端应在 Start 200 时可用：%d %q %v", rec.Code, version, err)
				}
			} else if rec.Code != http.StatusInternalServerError ||
				!strings.Contains(rec.Body.String(), "与当前面板不一致") ||
				strings.Contains(rec.Body.String(), a.settings.ClashSecret) || fileExists(starts) || a.engine.Running() {
				t.Fatalf("控制端点或密钥不一致应通过原 500 返回：%d %s", rec.Code, rec.Body)
			}
			if engineWanted(a.dataDir) != (mismatch != "port") {
				t.Fatal("Start 必须依就绪结果和既有意图保留 wanted")
			}
		})
	}
}

func setupResourceCore(t *testing.T) (*App, string) {
	t.Helper()
	a, starts := setupFakeEngine(t)
	a.settings.RulePreset = "cn-direct"
	a.settings.AdBlock = true
	a.settings.GeoIPEnable = true
	a.subs = []Sub{{ID: "test", Enabled: true, Name: "local"}}
	writeEngineFixture(t, a, "providers/test.json", `{"proxies":[]}`)
	if err := os.MkdirAll(filepath.Dir(a.antiAdPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	return a, starts
}

func TestEngineLateStartupResourcesSubmitOnceToReadyCore(t *testing.T) {
	a, starts := setupResourceCore(t)
	e := a.engine
	initial := e.ticket()
	entered, release := engineTestBarrier(t, a, "validate-url")
	start := make(chan error, 1)
	go func() { start <- e.Start() }()
	if !waitClosed(entered, 4*time.Second) {
		t.Fatal("配置构建后未进入内核校验")
	}
	if data, err := os.ReadFile(a.configPath()); err != nil || strings.Contains(string(data), "GEOSITE,") {
		t.Fatalf("初次构建应早于资源提交：%v", err)
	}
	writeGeoFile(t, a, geoSiteMinBytes+1024)
	writeGeoIPFile(t, a, fakeMMDB(geoIPMinBytes+1024))
	writeEngineFixture(t, a, "rules/"+antiAdFileName, strings.Repeat("x", antiAdMinBytes+1024))
	a.ensureGeoSiteAsync(initial)
	a.ensureGeoIPAsync(initial)
	a.ensureAntiAdAsync(initial)
	waitEngineFixture(t, func() bool { return a.geoSiteReady() && a.geoIPReady() && a.antiAdReady() })
	release()
	if err := engineTestResult(t, start); err != nil {
		t.Fatal(err)
	}
	a.bgTasks.Wait()
	if e.ticket().gen != initial.gen+1 || countFixtureLines(t, starts, "started") != 1 ||
		countFixtureLines(t, filepath.Join(a.dataDir, "reloads.log"), "started") != 1 {
		t.Fatal("启动构建遗漏的资源应向当前就绪代合计发出一次 PUT")
	}
	data, err := os.ReadFile(a.configPath())
	for _, want := range []string{"GEOSITE,cn,DIRECT", "GEOIP,CN,DIRECT", "RULE-SET,anti-ad,REJECT"} {
		if err != nil || !strings.Contains(string(data), want) {
			t.Fatalf("补交的 Go 配置缺少 %s：%v", want, err)
		}
	}
}

func TestEngineResourceApplicationRejectsConsumedStaleAndStopped(t *testing.T) {
	t.Run("consumed", func(t *testing.T) {
		a, _ := setupResourceCore(t)
		initial := a.engine.ticket()
		writeGeoFile(t, a, geoSiteMinBytes+1024)
		if err := a.EnsureGeoSite(false); err != nil {
			t.Fatal(err)
		}
		resource := committedRuleResource{ruleGeoSite, ruleGeoSite.signature(a)}
		if err := a.engine.Start(); err != nil {
			t.Fatal(err)
		}
		result, err := a.engine.reloadResource(initial, resource)
		if result != actionSkipped || err != nil || fileExists(filepath.Join(a.dataDir, "reloads.log")) {
			t.Fatalf("构建已引用的资源不需要重复提交：%v, %v", result, err)
		}
	})
	t.Run("stale-disabled-and-stopped", func(t *testing.T) {
		a, starts := setupResourceCore(t)
		e := a.engine
		initial := e.ticket()
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		writeGeoFile(t, a, geoSiteMinBytes+1024)
		if err := a.EnsureGeoSite(false); err != nil {
			t.Fatal(err)
		}
		old := committedRuleResource{ruleGeoSite, ruleGeoSite.signature(a)}
		if err := writeJSONAtomic(a.geoSiteMetaPath(), GeoDataMeta{Source: "replacement local source", Size: geoSiteMinBytes + 1024}); err != nil {
			t.Fatal(err)
		}
		if result, err := e.reloadResource(initial, old); result != actionSkipped || err != nil {
			t.Fatalf("已变更的旧来源应跳过：%v, %v", result, err)
		}
		current := committedRuleResource{ruleGeoSite, ruleGeoSite.signature(a)}
		running := e.ticket()
		a.settings.RulePreset = "proxy-all"
		a.settings.AdBlock = false
		hash := fileSHA256(a.configPath())
		if result, err := e.reloadResource(running, current); result != actionSkipped || err != nil ||
			hash != fileSHA256(a.configPath()) {
			t.Fatalf("当前配置不使用的资源应跳过：%v, %v", result, err)
		}
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		if result, err := e.reloadResource(running, current); result != actionSkipped || err != nil {
			t.Fatalf("停机后的补齐申请应跳过：%v, %v", result, err)
		}
		if e.Running() || engineWanted(a.dataDir) || fileExists(filepath.Join(a.dataDir, "reloads.log")) ||
			countFixtureLines(t, starts, "started") != 1 {
			t.Fatal("旧来源或停机后的申请产生了运行副作用")
		}
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		a.settings.RulePreset = "cn-direct"
		if result, err := e.reloadResource(running, current); result != actionSkipped || err != nil ||
			fileExists(filepath.Join(a.dataDir, "reloads.log")) {
			t.Fatalf("Stop 之前的申请不能接管下一个已就绪代：%v, %v", result, err)
		}
	})
}

func installCleanupCommandFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	t.Setenv("MLCLASH_NO_IPTABLES", "0")
	t.Setenv("MLCLASH_TEST_FIREWALL_LOG", logPath)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	for _, name := range []string{"iptables", "ip6tables"} {
		script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$MLCLASH_TEST_FIREWALL_LOG\"\nexit 1\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return logPath
}

func countFixtureLines(t *testing.T, path, want string) int {
	t.Helper()
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(body), "\n") {
		if line == want {
			n++
		}
	}
	return n
}

func TestEngineCleanupCommands(t *testing.T) {
	t.Run("startup-revoked", func(t *testing.T) {
		a, _ := setupFakeEngine(t)
		logPath := installCleanupCommandFixture(t)
		e := a.engine
		entered, release := engineTestBarrier(t, a, "ready-url")
		start := make(chan error, 1)
		go func() { start <- e.Start() }()
		if !waitClosed(entered, 4*time.Second) {
			t.Fatal("就绪探测未开始")
		}
		stop := make(chan error, 1)
		go func() { stop <- e.Stop() }()
		waitEngineFixture(t, func() bool { return e.ticket().duringStop })
		release()
		if err := engineTestResult(t, start); !errors.Is(err, errEngineRevoked) {
			t.Fatalf("Start 应被撤权：%v", err)
		}
		if err := engineTestResult(t, stop); err != nil {
			t.Fatal(err)
		}
		if n := countFixtureLines(t, logPath, "-t nat -X MLCLASH"); n != 1 {
			t.Fatalf("Start 与排队 Stop 一共应清理一次，实际 %d", n)
		}
	})
	t.Run("wait-retry", func(t *testing.T) {
		a, _ := setupFakeEngine(t)
		logPath := installCleanupCommandFixture(t)
		e := a.engine
		core := &workingCore{cmd: &exec.Cmd{}, done: make(chan struct{}), ready: true}
		e.core, e.wanted, e.running = core, true, true
		e.life.Lock()
		err := e.stopCoreLocked(0, 0)
		e.life.Unlock()
		if !errors.Is(err, errCoreReaping) || e.core != core {
			t.Fatalf("Wait 超时应保留原句柄：%v", err)
		}
		close(core.done)
		if err := e.Stop(); err != nil || e.core != nil {
			t.Fatalf("Wait 重试应完成：%v", err)
		}
		if n := countFixtureLines(t, logPath, "-t nat -X MLCLASH"); n != 1 {
			t.Fatalf("Wait 重试不应再次清理，实际 %d", n)
		}
	})
	t.Run("empty-fallback-and-exit", func(t *testing.T) {
		a, _ := setupFakeEngine(t)
		logPath := installCleanupCommandFixture(t)
		e := a.engine
		if err := os.MkdirAll(filepath.Join(a.dataDir, "enabled"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeEngineFixture(t, a, "enabled/blocked", "")
		if err := e.Stop(); err == nil {
			t.Fatal("非空目录应使标记删除失败")
		}
		if err := os.Remove(filepath.Join(a.dataDir, "enabled/blocked")); err != nil {
			t.Fatal(err)
		}
		if err := e.Stop(); err != nil {
			t.Fatal(err)
		}
		if n := countFixtureLines(t, logPath, "-t nat -X MLCLASH"); n != 1 {
			t.Fatalf("无核兜底应执行一次，标记应允许重试，实际清理 %d 次", n)
		}
		if err := e.Start(); err != nil {
			t.Fatal(err)
		}
		if err := e.core.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitEngineFixture(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.core == nil
		})
		if err := e.Shutdown(); err != nil {
			t.Fatal(err)
		}
		if n := countFixtureLines(t, logPath, "-t nat -X MLCLASH"); n != 2 {
			t.Fatalf("新代和无核兜底各清理一次，Shutdown 不重复回调清理，实际 %d", n)
		}
	})
}
