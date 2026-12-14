package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

const profileWithMlClashIgnoredSections = `port: 7891
socks-port: 7892
mixed-port: 7890
redir-port: 3333
tproxy-port: 3334
authentication: []
mode: rule
allow-lan: true
bind-address: "*"
external-controller: 127.0.0.1:9090
external-controller-future: 127.0.0.1:9091
iptables:
  enable: true
tls: {}
tuic-server: {}
clash-for-android: {}
future-extension:
  enabled: true
keys: []
proxies:
  - name: node-a
    type: ss
    server: example.invalid
    port: 443
rule-providers:
  custom:
    type: http
    behavior: domain
    url: https://example.invalid/rules.yaml
proxy-groups:
  - name: upstream
    type: select
    proxies: [node-a]
proxy-providers: {}
payload: []
description: test provider
dns:
  enable: true
sniffer:
  enable: true
profile:
  store-selected: true
rules:
  - MATCH,upstream
`

func TestProfileImportDetectsIgnoredTopLevelSectionsWithoutChangingProvider(t *testing.T) {
	res, err := ParseSubscription([]byte(profileWithMlClashIgnoredSections))
	if err != nil {
		t.Fatal(err)
	}
	if res.ProfileImportNotice == nil || res.ProfileImportNotice.Message != profileImportNoticeMessage {
		t.Fatalf("missing profile import notice: %+v", res.ProfileImportNotice)
	}
	want := []string{
		"port", "socks-port", "mixed-port", "redir-port", "tproxy-port",
		"authentication", "mode", "allow-lan", "bind-address", "external-controller",
		"iptables", "rules", "rule-providers", "proxy-groups", "dns", "sniffer", "profile",
		"keys", "proxy-providers", "payload", "description",
		"clash-for-android", "external-controller-future", "future-extension", "tls", "tuic-server",
	}
	if !slices.Equal(res.ProfileImportNotice.Fields, want) {
		t.Fatalf("ignored fields = %v, want %v", res.ProfileImportNotice.Fields, want)
	}
	if slices.Contains(res.ProfileImportNotice.Fields, "proxies") {
		t.Fatal("the consumed proxies field was reported as ignored")
	}
	provider := string(res.ProviderBytes)
	for _, line := range []string{"proxy-groups:", "dns:", "sniffer:", "rules:", "MATCH,upstream"} {
		if !strings.Contains(provider, line) {
			t.Fatalf("node import unexpectedly rewrote profile; missing %q in %s", line, provider)
		}
	}
}

func TestProfileTopLevelConsumptionClassification(t *testing.T) {
	if got := classifyProfileTopLevelField("proxies"); got != profileFieldConsumed {
		t.Fatalf("proxies classification = %v, want consumed", got)
	}
	for _, name := range []string{"keys", "proxy-providers", "payload", "providers", "nodes", "servers", "description"} {
		if got := classifyProfileTopLevelField(name); got != profileFieldLegalNotConsumed {
			t.Fatalf("%s classification = %v, want legal-not-consumed", name, got)
		}
	}
	if got := classifyProfileTopLevelField("future-extension"); got != profileFieldUnknown {
		t.Fatalf("unknown field classification = %v", got)
	}

	const proxy = `proxies:
  - name: node-a
    type: ss
    server: example.invalid
    port: 443
`
	tests := []struct {
		name string
		body string
		want []string
	}{
		{name: "consumed proxies only", body: proxy},
		{name: "legal key metadata", body: proxy + "keys: [provider-key]\n", want: []string{"keys"}},
		{
			name: "legal proxy-providers section",
			body: proxy + "proxy-providers:\n  remote:\n    type: file\n    path: ./nodes.yaml\n",
			want: []string{"proxy-providers"},
		},
		{
			name: "legal provider and platform metadata",
			body: proxy + "payload: []\nproviders: []\nnodes: []\nservers: []\nname: source\ndescription: meta\n",
			want: []string{"payload", "providers", "nodes", "servers", "name", "description"},
		},
		{name: "unknown extension", body: proxy + "future-extension:\n  enabled: true\n", want: []string{"future-extension"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseSubscription([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if len(tc.want) == 0 {
				if res.ProfileImportNotice != nil {
					t.Fatalf("consumed-only profile got notice: %+v", res.ProfileImportNotice)
				}
				return
			}
			if res.ProfileImportNotice == nil || !slices.Equal(res.ProfileImportNotice.Fields, tc.want) {
				t.Fatalf("notice fields = %+v, want %v", res.ProfileImportNotice, tc.want)
			}
			if res.ProfileImportNotice.Message != profileImportNoticeMessage {
				t.Fatalf("unexpected notice message: %q", res.ProfileImportNotice.Message)
			}
		})
	}
}

func TestProfileNoticePersistsAndAppearsInImportListAndUpdateResponses(t *testing.T) {
	a := newBackendTestApp(t)
	content, _ := json.Marshal(profileWithMlClashIgnoredSections)
	importReq := httptest.NewRequest("POST", "/api/subs/import",
		strings.NewReader(`{"name":"完整配置","content":`+string(content)+`}`))
	importRec := httptest.NewRecorder()
	a.handleImportSub(importRec, importReq)
	if importRec.Code != 200 {
		t.Fatalf("import failed: %d %s", importRec.Code, importRec.Body.String())
	}
	var imported struct {
		ID  string `json:"id"`
		Sub struct {
			ProfileImportNotice *ProfileImportNotice `json:"profileImportNotice"`
		} `json:"sub"`
	}
	if err := json.Unmarshal(importRec.Body.Bytes(), &imported); err != nil {
		t.Fatal(err)
	}
	if imported.ID == "" || imported.Sub.ProfileImportNotice == nil ||
		imported.Sub.ProfileImportNotice.Message != profileImportNoticeMessage {
		t.Fatalf("import response omitted profile notice: %s", importRec.Body.String())
	}

	var disk []Sub
	if err := readJSON(a.subsPath(), &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk) != 1 || disk[0].ProfileImportNotice == nil ||
		!slices.Equal(disk[0].ProfileImportNotice.Fields, imported.Sub.ProfileImportNotice.Fields) {
		t.Fatalf("notice was not persisted with the subscription: %+v", disk)
	}
	provider, err := os.ReadFile(a.providerPath(imported.ID))
	if err != nil || !strings.Contains(string(provider), "MATCH,upstream") || !strings.Contains(string(provider), "dns:") {
		t.Fatalf("provider bytes were changed during import: %v %s", err, provider)
	}

	listRec := httptest.NewRecorder()
	a.handleListSubs(listRec, httptest.NewRequest("GET", "/api/subs", nil))
	if !strings.Contains(listRec.Body.String(), profileImportNoticeMessage) {
		t.Fatalf("subscription list omitted persisted profile notice: %s", listRec.Body.String())
	}

	updateReq := httptest.NewRequest("PUT", "/api/subs/"+imported.ID, strings.NewReader(`{"interval":6}`))
	updateReq.SetPathValue("id", imported.ID)
	updateRec := httptest.NewRecorder()
	a.handleUpdateSub(updateRec, updateReq)
	if updateRec.Code != 200 || !strings.Contains(updateRec.Body.String(), profileImportNoticeMessage) {
		t.Fatalf("update response omitted profile notice: %d %s", updateRec.Code, updateRec.Body.String())
	}
}

func TestURIListHasNoIgnoredProfileNotice(t *testing.T) {
	res, err := ParseSubscription([]byte("ss://YWVzLTI1Ni1nY206cGFzcw@example.invalid:443#node"))
	if err != nil {
		t.Fatal(err)
	}
	if res.ProfileImportNotice != nil {
		t.Fatalf("URI list should not claim profile sections were ignored: %+v", res.ProfileImportNotice)
	}
}

func TestSubscriptionRefreshClearsStaleProfileNotice(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.SubProxyMode = "direct"
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			_, _ = w.Write([]byte(profileWithMlClashIgnoredSections))
			return
		}
		_, _ = w.Write([]byte("ss://YWVzLTI1Ni1nY206cGFzcw@example.invalid:443#node"))
	}))
	defer srv.Close()
	a.mu.Lock()
	a.subs = []Sub{{ID: "s_refresh", Name: "refresh", URL: srv.URL, Enabled: true}}
	a.mu.Unlock()

	if err := a.refreshSubByID("s_refresh"); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	firstNotice := a.subs[0].ProfileImportNotice
	a.mu.RUnlock()
	if firstNotice == nil || firstNotice.Message != profileImportNoticeMessage {
		t.Fatalf("first refresh did not persist notice: %+v", firstNotice)
	}
	var disk []Sub
	if err := readJSON(a.subsPath(), &disk); err != nil || len(disk) != 1 || disk[0].ProfileImportNotice == nil {
		t.Fatalf("notice missing after first refresh save: %v %+v", err, disk)
	}

	if err := a.refreshSubByID("s_refresh"); err != nil {
		t.Fatal(err)
	}
	a.mu.RLock()
	secondNotice := a.subs[0].ProfileImportNotice
	a.mu.RUnlock()
	if secondNotice != nil {
		t.Fatalf("profile notice survived refresh to a URI list: %+v", secondNotice)
	}
	disk = nil
	if err := readJSON(a.subsPath(), &disk); err != nil || len(disk) != 1 || disk[0].ProfileImportNotice != nil {
		t.Fatalf("cleared notice was not persisted: %v %+v", err, disk)
	}
	listRec := httptest.NewRecorder()
	a.handleListSubs(listRec, httptest.NewRequest("GET", "/api/subs", nil))
	if strings.Contains(listRec.Body.String(), profileImportNoticeMessage) {
		t.Fatalf("subscription response retained stale profile notice: %s", listRec.Body.String())
	}
}
