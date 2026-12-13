package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConfigSnapshotKeepsValuesAndPreparesDependenciesOnce(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.Mode = "rule"
	a.settings.AdBlock = true
	a.settings.GeoIPEnable = false
	a.settings.MixedPort = 17900
	a.qualityPortNum = 17901
	a.subs = []Sub{
		{ID: "old", Name: "原分组", Enabled: true, IncludeFilter: "  HK ", ExcludeFilter: " 过期 "},
		{ID: "missing", Name: "缺文件", Enabled: true},
		{ID: "disabled", Name: "关闭"},
	}
	for _, id := range []string{"old", "disabled"} {
		if err := os.WriteFile(a.providerPath(id), []byte(`{"proxies":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(a.ruleSetPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.ruleSetPath(), []byte("# comment\n203.0.113.0/24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.quality.Items = map[string]NodeQuality{"[原分组] A+": {Level: "risky"}, "safe": {Level: "good"}}
	input := a.snapshotConfig()

	a.mu.Lock()
	a.settings.Mode = "direct"
	a.settings.MixedPort = input.settings.MixedPort + 1
	a.settings.RulePreset = "proxy-all"
	a.subs[0] = Sub{ID: "old", Name: "替换", Enabled: false}
	a.mu.Unlock()
	deps, err := a.prepareConfig(input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mustRead(t, a.ruleProviderPath())), `"203.0.113.0/24"`) {
		t.Fatal("国内 IP 规则未派生为 YAML")
	}
	// After preparation, assembly uses the provider and rule readiness captured for this build.
	for _, path := range []string{a.providerPath("old"), a.ruleSetPath(), a.ruleProviderPath()} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	a.quality.Items["[原分组] A+"] = NodeQuality{Level: "good"}
	cfg := buildConfig(input.settings, deps)
	providers := cfg["proxy-providers"].(map[string]any)
	p := providers["old"].(map[string]any)
	if len(providers) != 1 || p["path"] != a.providerPath("old") || p["filter"] != "HK" || p["exclude-filter"] != "过期" || p["override"].(map[string]any)["additional-prefix"] != "[原分组] " {
		t.Fatalf("provider 未使用快照中的名称、路径和过滤条件 %#v", providers)
	}
	groups := cfg["proxy-groups"].([]any)
	if groups[2].(map[string]any)["name"] != "📦 原分组" || groups[1].(map[string]any)["exclude-filter"] != `^(?:\[原分组\] A\+)$` {
		t.Fatalf("分组或质量过滤不符 %#v", groups)
	}
	listener := cfg["listeners"].([]any)[0].(map[string]any)
	if cfg["mixed-port"] != 17900 || cfg["mode"] != "rule" || listener["port"] != 17901 {
		t.Fatalf("监听或模式未使用同一快照 %#v %#v", cfg, listener)
	}
	rules := cfg["rules"].([]any)
	if !reflect.DeepEqual(rules, []any{"RULE-SET,cn-ip,DIRECT", "IP-CIDR,127.0.0.0/8,DIRECT,no-resolve", "IP-CIDR,192.168.0.0/16,DIRECT,no-resolve", "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve", "IP-CIDR,172.16.0.0/12,DIRECT,no-resolve", "MATCH," + groupMain}) {
		t.Fatalf("规则或顺序不符 %#v", rules)
	}
	if _, err := os.Stat(a.ruleProviderPath()); !os.IsNotExist(err) {
		t.Fatalf("纯配置组装重新写了规则文件或状态异常 %v", err)
	}
	if _, err := os.Stat(a.qualityPortPath()); !os.IsNotExist(err) {
		t.Fatalf("纯配置组装写了质量端口或状态异常 %v", err)
	}
	if err := a.writeMinimalConfig(input.settings); err != nil {
		t.Fatal(err)
	}
	var minimal map[string]any
	if err := readJSON(a.configPath(), &minimal); err != nil {
		t.Fatal(err)
	}
	if minimal["mixed-port"] != float64(17900) || minimal["mode"] != "rule" || !reflect.DeepEqual(minimal["rules"], []any{"MATCH,DIRECT"}) {
		t.Fatalf("最小配置未保留快照和默认规则 %#v", minimal)
	}
}

func TestReloadUsesCapturedModeAndAllowsMetadataReads(t *testing.T) {
	t.Setenv("MLCLASH_NO_IPTABLES", "1")
	a := newBackendTestApp(t)
	a.settings.Mode = "global"
	a.settings.RulePreset = "proxy-all"
	a.subs = []Sub{{ID: "s_test", Name: "旧名称", Enabled: true}}
	if err := os.WriteFile(a.providerPath("s_test"), []byte(`{"proxies":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setReadyTestCore(a.engine)
	reloading, resume := make(chan struct{}), make(chan struct{})
	selected := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/configs":
			close(reloading)
			<-resume
		case r.URL.Path == "/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "local"})
		case r.URL.Path == "/configs":
			_, _ = w.Write([]byte(`{"mode":"global"}`))
		case r.URL.Path == "/proxies":
			_ = json.NewEncoder(w).Encode(map[string]any{"proxies": ProxyMap{"GLOBAL": {Now: "DIRECT", All: []string{groupMain}}}})
		case r.Method == "PUT" && r.URL.Path == "/proxies/GLOBAL":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			selected <- body["name"]
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	released := false
	defer func() {
		if !released {
			close(resume)
		}
	}()
	a.clash = NewClashClient(strings.TrimPrefix(srv.URL, "http://"), "")
	result := make(chan error, 1)
	go func() { result <- a.engine.Reload() }()
	select {
	case <-reloading:
	case err := <-result:
		t.Fatalf("未发出热重载请求 %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("热重载未到达本地核心")
	}
	readDone := make(chan bool, 1)
	go func() {
		a.mu.Lock()
		a.settings.Mode = "direct"
		a.subs[0].Name = "新名称"
		a.mu.Unlock()
		status, subs := httptest.NewRecorder(), httptest.NewRecorder()
		a.handleStatus(status, httptest.NewRequest("GET", "/api/status", nil))
		a.handleListSubs(subs, httptest.NewRequest("GET", "/api/subs", nil))
		readDone <- status.Code == 200 && subs.Code == 200 && strings.Contains(subs.Body.String(), "新名称")
	}()
	select {
	case ok := <-readDone:
		if !ok {
			t.Fatal("读接口未返回当前元数据")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("元数据读写被在途热重载阻塞")
	}
	close(resume)
	released = true
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	select {
	case group := <-selected:
		if group != groupMain {
			t.Fatalf("GLOBAL 选择了 %q", group)
		}
	default:
		t.Fatal("GLOBAL 未使用热重载时的模式")
	}
	var cfg map[string]any
	if err := readJSON(a.configPath(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["mode"] != "global" || !strings.Contains(string(mustRead(t, a.configPath())), "旧名称") {
		t.Fatalf("热重载配置没有保留操作开始时的值 %#v", cfg)
	}
}

func TestLocalMaintenanceDryRunKeepsConfigAndFallbackBehavior(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.Mode = "direct"
	a.settings.MixedPort = 17919
	a.settings.RulePreset = "proxy-all"
	checker := filepath.Join(a.dataDir, "check-config")
	script := "#!/bin/sh\n[ \"$1\" = -t ] && [ \"$4\" = -f ] && /bin/cp \"$5\" \"$3/checked-config\"\n"
	if err := os.WriteFile(checker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	checked := filepath.Join(a.dataDir, "checked-config")
	if err := a.appReloadDryRun(checker); err != nil {
		t.Fatal(err)
	}
	if data := string(mustRead(t, checked)); data != "mixed-port: 7890\nmode: rule\nlog-level: info\n" {
		t.Fatalf("维护的通用最小校验内容改变 %q", data)
	}
	if _, err := os.Stat(filepath.Join(a.kernelDir(), "dryrun-minimal.yaml")); !os.IsNotExist(err) {
		t.Fatalf("校验回退的临时文件未清理 %v", err)
	}
	a.subs = []Sub{{ID: "s_test", Name: "测试", Enabled: true}}
	if err := os.WriteFile(a.providerPath("s_test"), []byte(`{"proxies":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.appReloadDryRun(checker); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := readJSON(checked, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["mixed-port"] != float64(17919) || cfg["mode"] != "direct" || string(mustRead(t, checked)) != string(mustRead(t, a.configPath())) {
		t.Fatalf("完整校验没有使用现有公共配置及当前设置 %#v", cfg)
	}
	stopped := httptest.NewRecorder()
	a.handleEngineReload(stopped, httptest.NewRequest("POST", "/api/engine/reload", nil))
	if stopped.Code != 200 || a.engine.Running() {
		t.Fatalf("停机时没有生成完整配置缓存 %d %s", stopped.Code, stopped.Body.String())
	}
	a.subs = nil
	stopped = httptest.NewRecorder()
	a.handleEngineReload(stopped, httptest.NewRequest("POST", "/api/engine/reload", nil))
	if stopped.Code != 500 || !strings.Contains(stopped.Body.String(), "还没有订阅") || string(mustRead(t, a.configPath())) != string(mustRead(t, checked)) {
		t.Fatalf("显式停机生成改变了空订阅的错误处理 %d %s", stopped.Code, stopped.Body.String())
	}
}

func TestQualityPortConflictDoesNotPublishCandidates(t *testing.T) {
	t.Setenv("MLCLASH_NO_IPTABLES", "1")
	a := newBackendTestApp(t)
	a.settings.MixedPort, a.settings.RedirPort, a.settings.APIPort = 17919, 17929, 17939
	a.settings.RulePreset = "proxy-all"
	a.qualityPortNum = 17919
	a.subs = []Sub{{ID: "s_test", Name: "测试", Enabled: true}}
	if err := os.WriteFile(a.providerPath("s_test"), []byte(`{"proxies":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.qualityPortPath(), []byte("17919"), 0o600); err != nil {
		t.Fatal(err)
	}
	unchanged := func() {
		t.Helper()
		if a.qualityPortNum != 17919 || string(mustRead(t, a.qualityPortPath())) != "17919" {
			t.Fatal("配置候选替换了原有质量端口偏好")
		}
	}
	cfg, err := a.BuildConfig()
	if err != nil {
		t.Fatal(err)
	}
	if port := cfg["listeners"].([]any)[0].(map[string]any)["port"]; port != 17920 {
		t.Fatalf("冲突时应生成候选端口 17920，实际 %v", port)
	}
	unchanged()
	checker := filepath.Join(a.dataDir, "check-quality-config")
	if err := os.WriteFile(checker, []byte("#!/bin/sh\n[ \"$1\" = -t ] && [ \"$4\" = -f ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.appReloadDryRun(checker); err != nil {
		t.Fatal(err)
	}
	unchanged()
	if err := a.appReload(a.applyTicket()); err != nil {
		t.Fatal(err)
	}
	unchanged()
	a.mihomoPath = filepath.Join(a.dataDir, "missing-kernel")
	if err := a.engine.Start(); err == nil {
		t.Fatal("未安装内核时启动应失败")
	}
	unchanged()

	calls := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		if r.URL.Path == "/version" {
			_, _ = w.Write([]byte(`{"version":"local"}`))
			return
		}
		http.Error(w, "reject config", http.StatusBadRequest)
	}))
	defer srv.Close()
	setReadyTestCore(a.engine)
	a.clash = NewClashClient(strings.TrimPrefix(srv.URL, "http://"), "")
	if err := a.engine.Reload(); err == nil {
		t.Fatal("本地核心拒绝配置时重载应失败")
	}
	unchanged()
	if len(calls) != 1 || <-calls != "PUT /configs" {
		t.Fatal("未到达模拟的运行重载失败点")
	}
	// Restoring the desired settings does not prove what the core is listening on.
	a.settings.MixedPort = 17918
	a.scanNodeQuality()
	select {
	case request := <-calls:
		t.Fatalf("端口不明确却启动了探测相关请求 %s", request)
	default:
	}
	_, logs, unsubscribe := a.hub.SubscribeLogs()
	defer unsubscribe()
	found := false
	for _, log := range logs {
		if strings.Contains(log.Payload, "无法确认当前内核的质量探测端口") {
			found = true
		}
	}
	if !found {
		t.Fatal("跳过质量扫描缺少端口诊断")
	}
	unchanged()
}
