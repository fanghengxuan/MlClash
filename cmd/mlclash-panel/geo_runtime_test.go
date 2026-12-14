package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func publishReadyGeoSiteForTest(t *testing.T, a *App, body []byte, source string) string {
	t.Helper()
	err := publishValidatedFile(a.dataDir, a.geoSitePath(), body, 0o644, a.geoSiteReady, func(candidate string) ([]atomicSidecar, error) {
		meta, err := json.Marshal(GeoDataMeta{UpdatedAt: time.Now().Unix(), Source: source, Size: int64(len(body)), Count: 42})
		if err != nil {
			return nil, err
		}
		return []atomicSidecar{
			{path: a.geoSiteStampPath(), body: []byte(fileSignature(candidate)), perm: 0o600},
			{path: a.geoSiteMetaPath(), body: meta, perm: 0o600},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	signature := ruleGeoSite.signature(a)
	if signature == "" {
		t.Fatal("published GEO generation is not ready")
	}
	return signature
}

func TestGeoSiteStatusDistinguishesFileValidationFromKernelEffect(t *testing.T) {
	a := newBackendTestApp(t)
	if err := os.MkdirAll(a.dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.geoSitePath(), make([]byte, geoSiteMinBytes+10), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.geoSiteStampPath(), []byte(fileSignature(a.geoSitePath())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(a.geoSiteMetaPath(), GeoDataMeta{UpdatedAt: 1, Size: geoSiteMinBytes + 10, Count: 12, Source: "first"}); err != nil {
		t.Fatal(err)
	}
	oldSignature := ruleGeoSite.signature(a)
	a.engine.mu.Lock()
	a.engine.running = true
	a.engine.configuredResources = ruleGeoSite
	a.engine.loadedResourceSignatures = map[ruleResource]string{ruleGeoSite: oldSignature}
	a.engine.mu.Unlock()

	if err := os.WriteFile(a.geoSitePath(), make([]byte, geoSiteMinBytes+20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.geoSiteStampPath(), []byte(fileSignature(a.geoSitePath())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(a.geoSiteMetaPath(), GeoDataMeta{UpdatedAt: 2, Size: geoSiteMinBytes + 20, Count: 13, Source: "second"}); err != nil {
		t.Fatal(err)
	}
	runtime := a.ruleResourceRuntime(ruleGeoSite)
	if !runtime.Validated || runtime.Effective || !runtime.RestartRequired || runtime.State != "restart_required" {
		t.Fatalf("updated file incorrectly reported as effective: %+v", runtime)
	}
	status := a.geoSiteStatus()
	if status["downloadValidated"] != true || status["effective"] != false || status["restartRequired"] != true {
		t.Fatalf("status omitted file/runtime distinction: %#v", status)
	}

	a.engine.mu.Lock()
	a.engine.loadedResourceSignatures[ruleGeoSite] = ruleGeoSite.signature(a)
	a.engine.mu.Unlock()
	runtime = a.ruleResourceRuntime(ruleGeoSite)
	if !runtime.Effective || runtime.RestartRequired || runtime.State != "effective" {
		t.Fatalf("matching loaded signature should be effective: %+v", runtime)
	}
}

func TestRuleUpdateResponseReportsGeoSiteRestartSemantics(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.RulePreset = "cn-direct"
	geoBody := make([]byte, geoSiteMinBytes+4096)
	geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(geoBody)
	}))
	defer geoSrv.Close()
	oldURLs := geoSiteURLs
	geoSiteURLs = []string{geoSrv.URL}
	defer func() { geoSiteURLs = oldURLs }()

	var cidrs strings.Builder
	for i := 0; i < 600; i++ {
		fmt.Fprintf(&cidrs, "198.18.%d.%d/32\n", i/256, i%256)
	}
	ruleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(cidrs.String()))
	}))
	defer ruleSrv.Close()

	fakeKernel := filepath.Join(a.dataDir, "fake-mihomo")
	if err := os.WriteFile(fakeKernel, []byte("#!/bin/sh\necho 'rule cn => DIRECT, records: 42'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.mihomoPath = fakeKernel

	body, _ := json.Marshal(map[string]string{"url": ruleSrv.URL})
	req := httptest.NewRequest("POST", "/api/rules/update", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	a.handleRuleSetUpdate(rec, req)
	if rec.Code != 200 {
		t.Fatalf("rule update failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Geo struct {
			Ready             bool   `json:"ready"`
			DownloadValidated bool   `json:"downloadValidated"`
			Effective         bool   `json:"effective"`
			RestartRequired   bool   `json:"restartRequired"`
			RuntimeState      string `json:"runtimeState"`
		} `json:"geosite"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Geo.Ready || !resp.Geo.DownloadValidated || resp.Geo.Effective ||
		resp.Geo.RestartRequired || resp.Geo.RuntimeState != "kernel_stopped" {
		t.Fatalf("response did not distinguish validated file in stopped kernel: %+v", resp.Geo)
	}
	if !fileExists(a.geoSitePath()) {
		t.Fatal("validated GEO file was not published")
	}
}

func TestOrdinaryReloadDoesNotUpgradeGeoGeneration(t *testing.T) {
	tests := []struct {
		name       string
		reloadCode int
		wantErr    bool
	}{
		{name: "successful config reload", reloadCode: http.StatusNoContent},
		{name: "failed config reload", reloadCode: http.StatusInternalServerError, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MLCLASH_NO_IPTABLES", "1")
			a := newBackendTestApp(t)
			a.settings.Mode = "rule"
			a.settings.RulePreset = "cn-direct"
			a.subs = []Sub{{ID: "s_reload", Name: "reload", Enabled: true}}
			if err := writeFileAtomic(a.providerPath("s_reload"), []byte(`{"proxies":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			oldGeneration := publishReadyGeoSiteForTest(t, a, make([]byte, geoSiteMinBytes+11), "old")
			if err := a.WriteConfig(); err != nil {
				t.Fatal(err)
			}
			setReadyTestCore(a.engine)
			a.engine.mu.Lock()
			a.engine.configuredResources = ruleGeoSite
			a.engine.loadedResourceSignatures = map[ruleResource]string{ruleGeoSite: oldGeneration}
			a.engine.lastCfgHash = fileSHA256(a.configPath())
			a.engine.mu.Unlock()

			newGeneration := publishReadyGeoSiteForTest(t, a, make([]byte, geoSiteMinBytes+12), "new")
			if newGeneration == oldGeneration {
				t.Fatal("file update did not create a new committed generation")
			}
			var reloadCalls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "PUT" && r.URL.Path == "/configs":
					reloadCalls++
					w.WriteHeader(tc.reloadCode)
				case r.URL.Path == "/version":
					_, _ = w.Write([]byte(`{"version":"v-test"}`))
				case r.URL.Path == "/configs":
					_, _ = w.Write([]byte(`{"mode":"global","mixed-port":7890,"redir-port":3333}`))
				case r.URL.Path == "/proxies":
					_, _ = w.Write([]byte(`{"proxies":[{"name":"GLOBAL","type":"Selector","now":"DIRECT","all":["🚀 节点选择"]}]}`))
				case r.Method == "PUT" && r.URL.Path == "/proxies/GLOBAL":
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			a.clash = NewClashClient(strings.TrimPrefix(srv.URL, "http://"), "")
			a.mu.Lock()
			a.settings.Mode = "global"
			a.mu.Unlock()

			err := a.engine.Reload()
			if tc.wantErr {
				if err == nil {
					t.Fatal("failed config reload unexpectedly succeeded")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if reloadCalls != 1 {
				t.Fatalf("config reload calls = %d, want 1", reloadCalls)
			}
			a.engine.mu.Lock()
			loaded := a.engine.loadedResourceSignatures[ruleGeoSite]
			configured := a.engine.configuredResources&ruleGeoSite != 0
			a.engine.mu.Unlock()
			if loaded != oldGeneration || !configured {
				t.Fatalf("ordinary reload upgraded Geo generation: loaded=%q old=%q configured=%v", loaded, oldGeneration, configured)
			}
			runtime := a.ruleResourceRuntime(ruleGeoSite)
			if runtime.Effective || !runtime.RestartRequired || runtime.State != "restart_required" {
				t.Fatalf("ordinary reload incorrectly reported effective Geo cache: %+v", runtime)
			}
		})
	}
}

func TestKernelStartupSnapshotRequiresCommittedGeneration(t *testing.T) {
	a := newBackendTestApp(t)
	oldGeneration := publishReadyGeoSiteForTest(t, a, make([]byte, geoSiteMinBytes+21), "committed")
	err := publishValidatedFileWithHooks(a.dataDir, a.geoSitePath(), make([]byte, geoSiteMinBytes+22), 0o644, a.geoSiteReady,
		func(candidate string) ([]atomicSidecar, error) {
			meta, _ := json.Marshal(GeoDataMeta{UpdatedAt: time.Now().Unix(), Source: "interrupted", Size: int64(geoSiteMinBytes + 22)})
			return []atomicSidecar{
				{path: a.geoSiteStampPath(), body: []byte(fileSignature(candidate)), perm: 0o600},
				{path: a.geoSiteMetaPath(), body: meta, perm: 0o600},
			}, nil
		},
		atomicTransactionHooks{afterPublish: func(index int, _ *atomicTransaction) error {
			if index == 0 {
				return fmt.Errorf("%w", errAtomicTransactionInterrupted)
			}
			return nil
		}})
	if !errors.Is(err, errAtomicTransactionInterrupted) {
		t.Fatalf("expected interrupted generation, got %v", err)
	}
	if generation := ruleGeoSite.signature(a); generation != "" {
		t.Fatalf("mixed generation was treated as loadable: %q", generation)
	}
	if err := recoverAtomicTransactions(a.dataDir); err != nil {
		t.Fatal(err)
	}
	newGeneration := ruleGeoSite.signature(a)
	if newGeneration == "" || newGeneration == oldGeneration {
		t.Fatal("recovery did not commit the complete new generation")
	}
	a.engine.mu.Lock()
	a.engine.recordLoadedResourcesLocked(ruleGeoSite)
	loaded := a.engine.loadedResourceSignatures[ruleGeoSite]
	a.engine.mu.Unlock()
	if loaded != newGeneration {
		t.Fatalf("startup snapshot loaded=%q, want %q", loaded, newGeneration)
	}
}
