package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseCIDRList(t *testing.T) {
	in := `# 注释行
// 另一种注释
1.2.3.0/24
5.6.7.8
  9.9.9.9/32   # 行尾注释
2001:db8::/32
not-an-ip
1.2.3.0/24
`
	list, err := parseCIDRList([]byte(in))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	want := []string{"1.2.3.0/24", "5.6.7.8/32", "9.9.9.9/32", "2001:db8::/32"}
	if len(list) != len(want) {
		t.Fatalf("期望 %d 条，实际 %d：%v", len(want), len(list), list)
	}
	for i := range want {
		if list[i] != want[i] {
			t.Fatalf("第 %d 条应为 %s，实际 %s", i, want[i], list[i])
		}
	}
}

// 规则订阅：从给定地址下载、校验、落盘，并把元信息写入 meta.json
func TestRuleSetUpdateFromURL(t *testing.T) {
	a := newTestApp(t)

	// 造 1000 条看起来合理的 CIDR
	var sb strings.Builder
	for i := 0; i < 1000; i++ {
		sb.WriteString("10.")
		sb.WriteString(itoa(i / 256))
		sb.WriteString(".")
		sb.WriteString(itoa(i % 256))
		sb.WriteString(".0/24\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("# test\n" + sb.String()))
	}))
	defer srv.Close()

	meta, err := a.UpdateRuleSet(srv.URL)
	if err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if meta.Count < 900 {
		t.Fatalf("条数不合理: %d", meta.Count)
	}
	if !fileExists(a.ruleSetPath()) {
		t.Fatal("规则文件没有落盘")
	}
	got := a.loadRuleMeta()
	if got.Source != srv.URL || got.Count != meta.Count {
		t.Fatalf("meta 未正确保存: %+v", got)
	}
}

// 下载到错误页（内容不是 CIDR）时必须拒绝，不能覆盖原有规则
func TestRuleSetRejectsGarbage(t *testing.T) {
	a := newTestApp(t)
	orig := "1.2.3.0/24\n"
	if err := os.MkdirAll(filepath.Dir(a.ruleSetPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.ruleSetPath(), []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>404 not found</html>"))
	}))
	defer srv.Close()

	if _, err := a.UpdateRuleSet(srv.URL); err == nil {
		t.Fatal("内容非法时应当报错")
	}
	if got := string(readFileOrNil(a.ruleSetPath())); got != orig {
		t.Fatalf("非法内容不应覆盖原规则，现内容：%q", got)
	}
}

// 来源优先级：显式 url > 显式 preset > 自定义 > 默认预设
func TestResolveRuleCandidates(t *testing.T) {
	if got := resolveRuleCandidates("https://x/custom.txt", "17mon", "https://y/custom.txt"); len(got) != 1 || got[0] != "https://x/custom.txt" {
		t.Errorf("显式 url 应优先，实际 %v", got)
	}
	if got := resolveRuleCandidates("", "17mon", ""); len(got) != 2 || !strings.Contains(got[0], "17mon") {
		t.Errorf("应使用 17mon 预设的镜像，实际 %v", got)
	}
	if got := resolveRuleCandidates("", "custom", "https://z/mine.txt"); len(got) != 1 || got[0] != "https://z/mine.txt" {
		t.Errorf("自定义应生效，实际 %v", got)
	}
	if got := resolveRuleCandidates("", "", ""); len(got) == 0 || !strings.Contains(got[0], "chnroutes2") {
		t.Errorf("默认应回落到 chnroutes2，实际 %v", got)
	}
	t.Logf("✓ 来源优先级正确（默认 %s）", got0Of(resolveRuleCandidates("", "", "")))
}

func got0Of(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// 预设来源能真正用起来：把预设地址换成测试服务器
func TestPresetUpdateUsesMirrors(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 800; i++ {
		sb.WriteString("10.")
		sb.WriteString(itoa(i / 256))
		sb.WriteString(".")
		sb.WriteString(itoa(i % 256))
		sb.WriteString(".0/24\n")
	}
	// 第一个镜像故意失败，第二个成功，验证回退
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sb.String()))
	}))
	defer good.Close()

	saved := ruleSourcePresets[0].URLs
	ruleSourcePresets[0].URLs = []string{bad.URL, good.URL}
	defer func() { ruleSourcePresets[0].URLs = saved }()

	a := newTestApp(t)
	meta, err := a.updateRuleSetWith(findRulePreset("chnroutes2").URLs)
	if err != nil {
		t.Fatalf("预设更新失败: %v", err)
	}
	if meta.Source != good.URL {
		t.Errorf("应在镜像间回退到可用地址，实际 %s", meta.Source)
	}
	if meta.Count < 700 {
		t.Errorf("条数偏少: %d", meta.Count)
	}
	t.Logf("✓ 预设镜像回退生效：%s（%d 条）", meta.Source, meta.Count)
}

// 换规则来源时应当立刻重新下载，而不是只保存设置
func TestRuleSourceChangeTriggersFetch(t *testing.T) {
	hits := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hits <- r.URL.Path:
		default:
		}
		var b strings.Builder
		for i := 0; i < 600; i++ {
			fmt.Fprintf(&b, "10.%d.%d.0/24\n", i/256, i%256)
		}
		_, _ = io.WriteString(w, b.String())
	}))
	defer srv.Close()

	a := newBackendTestApp(t)
	if err := os.WriteFile(a.geoSitePath(), make([]byte, geoSiteMinBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.geoSiteStampPath(), []byte(fileSignature(a.geoSitePath())), 0o600); err != nil {
		t.Fatal(err)
	}
	old := a.settings
	old.RuleSourcePreset, old.RuleSourceURL = "custom", srv.URL+"/previous"
	version := a.ruleSourceVersion
	// 初始为默认预设，PUT 改成自定义来源 → 应检测到变化并重新下载
	body := `{"ruleSourcePreset":"custom","ruleSourceURL":"` + srv.URL + `/current"}`
	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.handlePutSettings(rec, req)
	if rec.Code != 200 {
		t.Fatalf("保存设置应成功，实际 %d：%s", rec.Code, rec.Body.String())
	}

	select {
	case path := <-hits:
		if path != "/current" {
			t.Fatalf("错误的切源请求 %s", path)
		}
		a.bgTasks.Wait() // 等异步下载真正写完，避免和 TempDir 清理冲突
	case <-time.After(5 * time.Second):
		t.Fatal("切换规则来源后没有触发下载")
	}
	a.bgTasks.Add(1)
	a.refreshCommittedRuleSource(version, old, a.applyTicket())
	select {
	case path := <-hits:
		t.Fatalf("已被后续提交替换的切源请求仍在下载 %s", path)
	default:
	}
	var meta RuleSetMeta
	if err := readJSON(a.ruleMetaPath(), &meta); err != nil || meta.Source != srv.URL+"/current" {
		t.Fatalf("切源未写入已提交的来源 %q, %v", meta.Source, err)
	}
}

func TestCommittedRuleSourceKeepsOriginalReloadTicket(t *testing.T) {
	a, starts := setupFakeEngine(t)
	a.settings.RulePreset = "cn-direct"
	a.subs = []Sub{{ID: "s_test", Name: "本地", Enabled: true}}
	writeEngineFixture(t, a, "providers/s_test.json", `{"proxies":[]}`)
	writeGeoFile(t, a, geoSiteMinBytes)
	writeEngineFixture(t, a, geoSiteStampName, fileSignature(a.geoSitePath()))
	if err := a.engine.Start(); err != nil {
		t.Fatal(err)
	}
	old := a.applyTicket()
	var body strings.Builder
	for i := 0; i < 600; i++ {
		fmt.Fprintf(&body, "10.%d.%d.0/24\n", i/256, i%256)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, body.String())
	}))
	defer srv.Close()
	defer a.bgTasks.Wait()
	defer func() {
		if !waitClosed(release, 0) {
			close(release)
		}
	}()
	patch := fmt.Sprintf(`{"ruleSourcePreset":"custom","ruleSourceURL":%q}`, srv.URL)
	putMetadata(t, a.handlePutSettings, "/api/settings", "", patch, 200)
	if !waitClosed(entered, 3*time.Second) {
		t.Fatal("切源下载未开始")
	}
	if err := a.engine.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := a.engine.Start(); err != nil {
		t.Fatal(err)
	}
	if current := a.applyTicket(); current.gen != old.gen+1 || current.stopSeq == old.stopSeq {
		t.Fatalf("预期显式 Stop 后有另一个就绪代：旧 %v，新 %v", old, current)
	}
	close(release)
	a.bgTasks.Wait()
	if meta := a.loadRuleMeta(); meta.Source != srv.URL || meta.Count != 600 {
		t.Fatalf("已获准的下载应沿用原落盘步骤：%+v", meta)
	}
	reloads := filepath.Join(a.dataDir, "reloads.log")
	if fileExists(reloads) || countFixtureLines(t, starts, "started") != 2 || !engineWanted(a.dataDir) {
		t.Fatal("旧切源任务越过 Stop 应用到新代，或破坏了新代的 wanted")
	}
	// 证明有可应用的新配置，防止空操作让旧票据检查误通过。
	if err := a.appReload(a.applyTicket()); err != nil {
		t.Fatal(err)
	}
	if countFixtureLines(t, reloads, "started") != 1 {
		t.Fatal("当前代未能应用刚落盘的规则")
	}
}
