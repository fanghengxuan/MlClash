package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func putMetadata(t *testing.T, handler http.HandlerFunc, path, id, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PUT", path, strings.NewReader(body))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("PUT %s returned %d, want %d, body %s", path, rec.Code, want, rec.Body.String())
	}
	return rec
}

func assertNoMetadataStages(t *testing.T, a *App) {
	t.Helper()
	stages, err := filepath.Glob(filepath.Join(a.dataDir, ".*.json.stage-*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("metadata stage residue: %v (%v)", stages, err)
	}
}

func TestSettingsSaveValidatesAndPublishesOnlyAfterRename(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.RulePreset = "proxy-all"
	a.settings.PanelPassword = "before"
	a.session = "existing"
	if err := a.saveSettings(); err != nil {
		t.Fatal(err)
	}
	before, path := a.settings, a.settingsPath()
	original := string(mustRead(t, path))
	putMetadata(t, a.handlePutSettings, "/api/settings", "", `{"mode":"direct","logLevel":"warning","dnsMode":"bad"}`, 400)
	if a.settings != before || string(mustRead(t, path)) != original {
		t.Fatal("invalid patch changed settings")
	}
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "sentinel"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	patch := fmt.Sprintf(`{"panelPassword":"after","logLevel":"warning","ruleSourcePreset":"custom","ruleSourceURL":%q,"adBlock":true,"geoipEnable":true}`, srv.URL)
	putMetadata(t, a.handlePutSettings, "/api/settings", "", patch, 500)
	a.bgTasks.Wait()
	if a.settings != before || a.session != "existing" || a.hub.LogRank() != logLevelRank("info") || a.settingsVersion != 0 || a.ruleSourceVersion != 0 || hits.Load() != 0 {
		t.Fatal("failed save published settings, invalidated session, or started a rule update")
	}
	if string(mustRead(t, path+".original")) != original || string(mustRead(t, filepath.Join(path, "sentinel"))) != "keep" {
		t.Fatal("failed rename changed existing data")
	}
	assertNoMetadataStages(t, a)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".original", path); err != nil {
		t.Fatal(err)
	}
	putMetadata(t, a.handlePutSettings, "/api/settings", "", `{"mode":"direct","panelPassword":"after","logLevel":"warning"}`, 200)
	var disk Settings
	if err := readJSON(path, &disk); err != nil {
		t.Fatal(err)
	}
	if disk != a.settings || disk.Mode != "direct" || disk.PanelPassword != "after" || a.session != "" || a.hub.LogRank() != logLevelRank("warning") {
		t.Fatal("successful settings update did not publish disk, session, and log level together")
	}
	assertNoMetadataStages(t, a)
}

func TestSettingsSavedWhenRuntimeReloadFails(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.RulePreset = "proxy-all"
	setReadyTestCore(a.engine) // full configuration is unavailable because there are no subscriptions
	rec := putMetadata(t, a.handlePutSettings, "/api/settings", "", `{"mode":"global"}`, 500)
	var disk Settings
	if err := readJSON(a.settingsPath(), &disk); err != nil {
		t.Fatal(err)
	}
	if disk != a.settings || disk.Mode != "global" || !strings.Contains(rec.Body.String(), "设置已保存，但应用到内核失败") || !strings.Contains(rec.Body.String(), `"mode":"global"`) {
		t.Fatalf("unexpected saved-but-not-applied response %s", rec.Body.String())
	}
}

func TestSubSaveValidatesAndKeepsEditCompatibility(t *testing.T) {
	a := newBackendTestApp(t)
	a.subs = []Sub{{ID: "s_a", Name: "Original", URL: "https://example.invalid/sub?token=before", Interval: 6, Enabled: true}, {ID: "s_b", Name: "Other"}}
	if err := a.saveSubsLocked(); err != nil {
		t.Fatal(err)
	}
	path, before := a.subsPath(), slices.Clone(a.subs)
	original := string(mustRead(t, path))
	putMetadata(t, a.handleUpdateSub, "/api/subs/s_a", "s_a", `{"name":" other ","interval":1}`, 400)
	putMetadata(t, a.handleUpdateSub, "/api/subs/s_a", "s_a", `{"name":"Renamed","url":"ftp://example.invalid/sub"}`, 400)
	putMetadata(t, a.handleUpdateSub, "/api/subs/missing", "missing", `{"name":"Unused"}`, 404)
	if !slices.Equal(a.subs, before) || string(mustRead(t, path)) != original {
		t.Fatal("an invalid edit changed a subscription")
	}
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	patch := `{"name":" Renamed ","url":"https://example.invalid/sub?token=***","interval":-1,"enabled":false,"includeFilter":" HK ","excludeFilter":" unsupported "}`
	putMetadata(t, a.handleUpdateSub, "/api/subs/s_a", "s_a", patch, 500)
	if !slices.Equal(a.subs, before) || string(mustRead(t, path+".original")) != original {
		t.Fatal("failed save published subscription changes")
	}
	assertNoMetadataStages(t, a)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".original", path); err != nil {
		t.Fatal(err)
	}
	putMetadata(t, a.handleUpdateSub, "/api/subs/s_a", "s_a", patch, 200)
	var disk []Sub
	if err := readJSON(path, &disk); err != nil {
		t.Fatal(err)
	}
	want := Sub{ID: "s_a", Name: "Renamed", URL: before[0].URL, IncludeFilter: "HK", ExcludeFilter: "unsupported"}
	if !slices.Equal(a.subs, disk) || disk[0] != want || disk[1] != before[1] {
		t.Fatalf("subscription metadata differs from saved edit %#v", disk)
	}
	assertNoMetadataStages(t, a)
}

func TestMetadataStagesSurviveJanitorAndRejectStaleCandidates(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.RulePreset = "proxy-all"
	a.subs = []Sub{{ID: "s_a", Name: "Before"}}
	s, sv, uv := a.settings, a.settingsVersion, a.subsVersion
	s.PanelPassword, s.LogLevel = "stale", "debug"
	settingsStage, err := stageMetadataJSON(a.settingsPath(), s)
	if err != nil {
		t.Fatal(err)
	}
	subStage, err := stageMetadataJSON(a.subsPath(), []Sub{{ID: "s_a", Name: "Stale"}})
	if err != nil {
		t.Fatal(err)
	}
	secondStage, err := stageMetadataJSON(a.subsPath(), a.subs)
	if err != nil || secondStage == subStage {
		t.Fatalf("staging did not use an exclusive name %q, %v", secondStage, err)
	}
	legacyTemp := filepath.Join(a.dataDir, "cleanup.tmp")
	if err := os.WriteFile(legacyTemp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staleTemp := filepath.Join(a.dataDir, "stale.tmp")
	if err := os.WriteFile(staleTemp, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(staleTemp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	a.CleanupStorage()
	if _, err := os.Stat(legacyTemp); err != nil {
		t.Fatalf("janitor removed a fresh temporary file that another writer may own: %v", err)
	}
	if _, err := os.Stat(staleTemp); !os.IsNotExist(err) {
		t.Fatalf("janitor did not remove a stale temporary file: %v", err)
	}
	for _, stage := range []string{settingsStage, subStage, secondStage} {
		info, err := os.Stat(stage)
		if err != nil || info.Mode().Perm() != 0o600 || filepath.Dir(stage) != a.dataDir {
			t.Fatalf("private sibling stage missing or has wrong permissions %s, %v", stage, err)
		}
		defer os.Remove(stage)
	}
	if err := a.restoreBackup(&BackupBundle{Kind: backupKind, Format: 1, Settings: []byte(`{"panelPassword":"restored","rulePreset":"proxy-all"}`), Subs: []Sub{{ID: "s_a", Name: "Restored"}}}); err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	a.handleLogin(login, httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"password":"restored"}`)))
	if login.Code != 200 || a.session == "" {
		t.Fatal("could not establish a post-restore session")
	}
	currentSession := a.session
	if ok, err := a.commitSettingsCandidate(settingsStage, s, sv, a.applyTicket()); ok || err != nil {
		t.Fatalf("stale settings candidate got %v, %v", ok, err)
	}
	a.mu.Lock()
	ok, err := a.commitSubsCandidateLocked(subStage, []Sub{{ID: "s_a", Name: "Stale"}}, uv)
	a.mu.Unlock()
	if ok || err != nil || a.session != currentSession || a.hub.LogRank() != logLevelRank("info") {
		t.Fatalf("stale staged edits changed a newer commit %v, %v", ok, err)
	}
	putMetadata(t, a.handleUpdateSub, "/api/subs/s_a", "s_a", `{"interval":5}`, 200)
	if a.subs[0].Name != "Restored" || a.subs[0].Interval != 5 {
		t.Fatalf("recomputed patch lost restored subscription values %#v", a.subs)
	}
}

func TestSubEditRetryKeepsFirstClassification(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.SubProxyMode = "direct"
	var oldRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/before" {
			oldRequests.Add(1)
		}
		_, _ = w.Write([]byte("fixture: has no proxy entries"))
	}))
	defer srv.Close()
	oldURL, currentURL := srv.URL+"/before", srv.URL+"/after"
	a.subs = []Sub{{ID: "s_a", Name: "Before", URL: oldURL}}
	name := "Ordinary edit"
	stages := 0
	code, err := a.updateSub(context.Background(), "s_a", subPatch{Name: &name, URL: &oldURL}, func(path string, value any) (string, error) {
		stages++
		if stages == 1 {
			// Publish a different source while the original candidate is being staged.
			if code, err := a.updateSub(context.Background(), "s_a", subPatch{URL: &currentURL}, stageMetadataJSON); code != 500 || err == nil {
				t.Fatalf("测试换链未走既有失败分支 %d %v", code, err)
			}
		}
		return stageMetadataJSON(path, value)
	})
	if code != 500 || err == nil || !strings.Contains(err.Error(), "订阅来源已变更") || stages != 1 || oldRequests.Load() != 0 {
		t.Fatalf("普通编辑改变了来源或错误口径 %d %v stages=%d oldRequests=%d", code, err, stages, oldRequests.Load())
	}
	var disk []Sub
	if err := readJSON(a.subsPath(), &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk) != 1 || disk[0] != a.subs[0] || disk[0].URL != currentURL || disk[0].Name != "Before" {
		t.Fatalf("旧候选覆盖了较新的换链结果 %#v", disk)
	}
	assertNoMetadataStages(t, a)
}

func TestSubEditRetryRebasesDisplayChanges(t *testing.T) {
	a := newBackendTestApp(t)
	currentURL := "https://example.invalid/current"
	a.subs = []Sub{{ID: "s_a", Name: "Before", URL: currentURL, NodeCount: 1}}
	name := "Ordinary edit"
	stages := 0
	code, err := a.updateSub(context.Background(), "s_a", subPatch{Name: &name, URL: &currentURL}, func(path string, value any) (string, error) {
		stages++
		if stages == 1 {
			a.mu.Lock()
			a.subs[0].NodeCount = 2
			err := a.saveSubsLocked()
			a.mu.Unlock()
			if err != nil {
				return "", err
			}
		}
		return stageMetadataJSON(path, value)
	})
	if code != 200 || err != nil || stages != 2 || a.subs[0].Name != name || a.subs[0].NodeCount != 2 || a.subs[0].URL != currentURL {
		t.Fatalf("普通编辑未在最新展示值上重算 %d %v stages=%d subs=%#v", code, err, stages, a.subs)
	}
	assertNoMetadataStages(t, a)
}

func TestHubProviderCountsCheckSourceAndCoreGeneration(t *testing.T) {
	for _, scope := range []string{"source", "source-aba", "restore", "generation", "same-generation-exit", "metadata"} {
		t.Run(scope, func(t *testing.T) {
			a := newBackendTestApp(t)
			original := Sub{ID: "s_a", Name: "Before", URL: "https://example.invalid/before", NodeCount: 1, Status: "error", Error: "old error"}
			a.subs = []Sub{original}
			a.noteSubSourceLocked(original.ID)
			setReadyTestCore(a.engine)
			arrived, resume := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(arrived)
				<-resume
				_, _ = w.Write([]byte(`{"providers":{"s_a":{"proxies":[{"name":"x"},{"name":"y"}]}}}`))
			}))
			defer srv.Close()
			released := false
			defer func() {
				if !released {
					close(resume)
				}
			}()
			a.clash = NewClashClient(strings.TrimPrefix(srv.URL, "http://"), "")
			done := make(chan struct{})
			go func() { a.hub.syncProviderCounts(); close(done) }()
			select {
			case <-arrived:
			case <-time.After(3 * time.Second):
				t.Fatal("provider sync did not query local server")
			}
			switch scope {
			case "source", "source-aba":
				a.mu.Lock()
				a.subs[0].URL = "https://example.invalid/after"
				a.noteSubSourceLocked(original.ID)
				if scope == "source-aba" {
					a.subs[0].URL = original.URL
					a.noteSubSourceLocked(original.ID)
				}
				a.mu.Unlock()
			case "restore":
				// The metadata replacement occurs even if its legacy live apply fails.
				b := &BackupBundle{Kind: backupKind, Subs: []Sub{original}}
				if err := a.restoreBackup(b); err == nil || !strings.Contains(err.Error(), "没有可用的订阅") {
					t.Fatalf("恢复未执行原有保存及应用步骤 %v", err)
				}
			case "generation":
				a.engine.mu.Lock()
				a.engine.gen++
				a.engine.mu.Unlock()
			case "same-generation-exit":
				// Wait completed but the exit callback can still be queued on life.
				a.engine.mu.Lock()
				close(a.engine.core.done)
				a.engine.mu.Unlock()
			case "metadata":
				name := "After"
				if code, err := a.updateSub(context.Background(), original.ID, subPatch{Name: &name}, stageMetadataJSON); code != 200 || err != nil {
					t.Fatalf("测试普通编辑未保存 %d %v", code, err)
				}
			}
			a.mu.RLock()
			version := a.subSourceVersions[original.ID]
			metadataVersion := a.subsVersion
			a.mu.RUnlock()
			close(resume)
			released = true
			<-done
			if a.subSourceVersions[original.ID] != version {
				t.Fatal("Hub 展示写回推进了来源版本")
			}
			if scope == "metadata" {
				if got := a.subs[0]; got.Name != "After" || got.NodeCount != 2 || got.Status != "ok" || a.subsVersion == metadataVersion {
					t.Fatalf("Hub 未合并仍有效的展示统计 %#v", got)
				}
			} else if got := a.subs[0]; got.NodeCount != 1 || got.Status != "error" || a.subsVersion != metadataVersion {
				t.Fatalf("Hub 发布了过期的展示统计 %#v", got)
			}
		})
	}
}

func TestLegacySubURLChangeStillPersistsAtRefreshResult(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.SubProxyMode = "direct"
	a.subs = []Sub{{ID: "s_a", Name: "Before", URL: "https://example.invalid/before", Enabled: true}}
	if err := a.saveSubsLocked(); err != nil {
		t.Fatal(err)
	}
	oldConfig := `{"proxies":[{"name":"old"}]}`
	if err := os.WriteFile(a.providerPath("s_a"), []byte(oldConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	original := string(mustRead(t, a.subsPath()))
	arrived, resume := make(chan struct{}), make(chan struct{})
	var first sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() { close(arrived) })
		<-resume
		_, _ = w.Write([]byte("fixture: has no proxy entries"))
	}))
	defer srv.Close()
	var release sync.Once
	defer release.Do(func() { close(resume) })
	result := make(chan int, 1)
	go func() {
		body := fmt.Sprintf(`{"name":"After","url":%q}`, srv.URL)
		req := httptest.NewRequest("PUT", "/api/subs/s_a", strings.NewReader(body))
		req.SetPathValue("id", "s_a")
		rec := httptest.NewRecorder()
		a.handleUpdateSub(rec, req)
		result <- rec.Code
	}()
	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		t.Fatal("URL edit did not reach the local source")
	}
	a.mu.RLock()
	inFlight := a.subs[0]
	a.mu.RUnlock()
	if inFlight.URL != srv.URL || inFlight.Name != "After" || string(mustRead(t, a.subsPath())) != original {
		t.Fatal("URL edit changed the legacy in-memory/disk commit points")
	}
	release.Do(func() { close(resume) })
	if got := <-result; got != 500 {
		t.Fatalf("failed URL edit returned %d", got)
	}
	var disk []Sub
	if err := readJSON(a.subsPath(), &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk) != 1 || disk[0].URL != srv.URL || disk[0].Status != "error" || string(mustRead(t, a.providerPath("s_a"))) != oldConfig {
		t.Fatalf("failed URL refresh changed legacy error or provider behavior %#v", disk)
	}
}

func TestLegacyRestoreStillStopsAfterSecondSaveFails(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.PanelPassword, a.session = "old", "existing"
	if err := os.Mkdir(a.subsPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	b := &BackupBundle{
		Kind: backupKind, Format: 1, Settings: []byte(`{"panelPassword":"restored"}`),
		Subs: []Sub{{ID: "s_a", Name: "Restored"}}, Providers: map[string]string{"s_a": `{"proxies":[]}`},
	}
	if err := a.restoreBackup(b); err == nil {
		t.Fatal("restore unexpectedly succeeded")
	}
	var disk Settings
	if err := readJSON(a.settingsPath(), &disk); err != nil {
		t.Fatal(err)
	}
	if disk != a.settings || disk.PanelPassword != "restored" || !slices.Equal(a.subs, b.Subs) || a.session != "existing" || fileExists(a.providerPath("s_a")) {
		t.Fatal("second save failure changed the legacy restore commit order")
	}
	assertNoMetadataStages(t, a)
}
