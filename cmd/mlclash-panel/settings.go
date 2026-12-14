package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Settings 面板/引擎的全部可配置项，持久化到 dataDir/settings.json。
type Settings struct {
	Mode          string `json:"mode"`          // rule | global | direct
	AllowLan      bool   `json:"allowLan"`      // 允许 LAN 访问代理端口
	RedirPort     int    `json:"redirPort"`     // 透明代理 TCP 入口
	MixedPort     int    `json:"mixedPort"`     // HTTP/SOCKS 混合端口
	LogLevel      string `json:"logLevel"`      // silent|error|warning|info|debug
	AutoStart     bool   `json:"autoStart"`     // 开机自启
	BlockQuic     bool   `json:"blockQuic"`     // 阻断 UDP/443，逼回 TCP
	RouterSelf    bool   `json:"routerSelf"`    // 是否也代理路由器自身流量（实验）
	SubInterval   int    `json:"subInterval"`   // 订阅自动更新间隔（小时，0=关闭）
	PanelPassword string `json:"panelPassword"` // 空=免密
	RulePreset    string `json:"rulePreset"`    // cn-direct | proxy-all
	Sniffer       bool   `json:"sniffer"`       // 域名嗅探

	// 订阅拉取策略（对齐 fancyss / MerlinClash 的实现）
	SubUA        string `json:"subUA"`        // default|curl|v2rayn|v2rayng|shadowrocket|custom
	SubUACustom  string `json:"subUACustom"`  // SubUA=custom 时生效
	SubInsecure  bool   `json:"subInsecure"`  // 跳过证书校验（路由器时间不准时必需）
	SubProxyMode string `json:"subProxyMode"` // auto|direct|proxy
	// 国内 IP 规则订阅
	RuleSourcePreset string `json:"ruleSourcePreset"` // 预设来源 id（chnroutes2/17mon/loyalsoldier/custom）
	RuleSourceURL    string `json:"ruleSourceURL"`    // 自定义规则源，留空用内置镜像
	RuleAutoUpdate   bool   `json:"ruleAutoUpdate"`   // 自动更新
	RuleIntervalH    int    `json:"ruleIntervalH"`    // 更新间隔（小时）
	LanIf            string `json:"lanIf"`            // 局域网接口，默认 br0
	GeoIPEnable      bool   `json:"geoipEnable"`      // 可选：用 country.mmdb 做 GEOIP,CN 直连（额外约 7.6MB）
	AdBlock          bool   `json:"adBlock"`          // 可选：anti-AD + category-ads-all 去广告（仅规则模式）

	// 定时重启内核
	AutoRestart       bool   `json:"autoRestart"`       // 是否启用定时重启
	RestartEveryHours int    `json:"restartEveryHours"` // 每 N 小时重启一次（1..168）
	RestartAt         string `json:"restartAt"`         // 每天固定时刻 "HH:MM"，空=不用

	// 自动选择组（url-test）参数
	AutoIntervalSec int `json:"autoIntervalSec"` // 测速间隔秒（30..3600）
	AutoToleranceMs int `json:"autoToleranceMs"` // 容差毫秒（0..1000）

	// DNS（默认关闭，路由器上通常交给 dnsmasq；需要 fake-ip/自定义上游时再开）
	DNSEnable      bool   `json:"dnsEnable"`
	DNSMode        string `json:"dnsMode"`        // redir-host | fake-ip
	DNSListen      string `json:"dnsListen"`      // 如 0.0.0.0:1053，空=不监听
	DNSNameserver  string `json:"dnsNameserver"`  // 逗号分隔，如 "223.5.5.5,119.29.29.29"
	DNSFallback    string `json:"dnsFallback"`    // 逗号分隔，如 "1.1.1.1,8.8.8.8"
	DNSFakeIPRange string `json:"dnsFakeIpRange"` // fake-ip 网段，仅 fake-ip 模式

	// 内部字段，不通过 API 暴露
	ClashSecret string `json:"clashSecret"`
	APIPort     int    `json:"apiPort"`
}

func (a *App) settingsSnapshot() Settings {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.settings
}

func defaultSettings() Settings {
	return Settings{
		Mode:             "rule",
		AllowLan:         true,
		RedirPort:        3333,
		MixedPort:        7890,
		LogLevel:         "info",
		AutoStart:        true,
		BlockQuic:        true,
		SubInterval:      6,
		RulePreset:       "cn-direct",
		Sniffer:          true,
		SubUA:            "default",
		SubInsecure:      true,
		SubProxyMode:     "auto",
		RuleSourcePreset: defaultRulePresetID,
		RuleAutoUpdate:   true,
		RuleIntervalH:    24,
		LanIf:            "br0",

		AutoRestart:       false,
		RestartEveryHours: 24,
		RestartAt:         "",
		AutoIntervalSec:   300,
		AutoToleranceMs:   50,

		DNSEnable:      false,
		DNSMode:        "redir-host",
		DNSListen:      "",
		DNSNameserver:  "223.5.5.5,119.29.29.29",
		DNSFallback:    "1.1.1.1,8.8.8.8",
		DNSFakeIPRange: "198.18.0.1/16",

		APIPort: 9090,
	}
}

func (a *App) loadSettings() {
	a.settings = defaultSettings()
	b, err := os.ReadFile(a.settingsPath())
	if err == nil {
		_ = json.Unmarshal(b, &a.settings)
	}
	if a.settings.ClashSecret == "" {
		a.settings.ClashSecret = randomToken(24)
	}
	if a.settings.APIPort == 0 {
		a.settings.APIPort = 9090
	}
	// 兜底纠错
	if a.settings.Mode != "rule" && a.settings.Mode != "global" && a.settings.Mode != "direct" {
		a.settings.Mode = "rule"
	}
	if a.settings.RedirPort <= 0 {
		a.settings.RedirPort = 3333
	}
	if a.settings.MixedPort <= 0 {
		a.settings.MixedPort = 7890
	}
	if a.settings.LanIf == "" {
		a.settings.LanIf = "br0"
	}
	if a.settings.LogLevel == "" {
		a.settings.LogLevel = "info"
	}
	// 定时重启相关字段的兜底纠错（老版本 settings.json 没有这些键）
	if a.settings.RestartEveryHours < 1 || a.settings.RestartEveryHours > 168 {
		a.settings.RestartEveryHours = 24
	}
	if a.settings.RestartAt != "" && !restartAtPattern.MatchString(a.settings.RestartAt) {
		a.settings.RestartAt = ""
	}
	if a.settings.AutoIntervalSec < 30 || a.settings.AutoIntervalSec > 3600 {
		a.settings.AutoIntervalSec = 300
	}
	if a.settings.AutoToleranceMs < 0 || a.settings.AutoToleranceMs > 1000 {
		a.settings.AutoToleranceMs = 50
	}
	a.saveSettings()
}

func (a *App) settingsPath() string { return filepath.Join(a.dataDir, "settings.json") }

func (a *App) saveSettings() error {
	return replaceMetadataJSON(a.settingsPath(), a.settings)
}

// publishSettingsLocked invalidates outstanding candidates and source intents
// whenever an entry point changes the corresponding settings.
func (a *App) publishSettingsLocked(s Settings) bool {
	changed := a.settings.RuleSourcePreset != s.RuleSourcePreset || a.settings.RuleSourceURL != s.RuleSourceURL
	a.settings = s
	a.settingsVersion++
	if changed {
		a.ruleSourceVersion++
	}
	return changed
}

func (a *App) commitSettingsCandidate(tmp string, s Settings, version uint64, ticket engineTicket) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if version != a.settingsVersion {
		return false, nil
	}
	if err := publishAtomicStage(tmp, a.settingsPath()); err != nil {
		return false, err
	}
	prev := a.settings
	sourceChanged := a.publishSettingsLocked(s)
	if prev.PanelPassword != s.PanelPassword {
		a.session = ""
	}
	if prev.LogLevel != s.LogLevel && a.hub != nil {
		a.hub.SetLogLevel(s.LogLevel)
	}
	if sourceChanged {
		a.bgTasks.Add(1)
		go a.refreshCommittedRuleSource(a.ruleSourceVersion, s, ticket)
	}
	return true, nil
}

// validateSettings 校验外部传入的改动并返回给前端的完整设置。
var errSettingsInvalid = errors.New("设置不合法")

func (s *Settings) applyPatch(p map[string]any) error {
	if v, ok := p["mode"].(string); ok {
		switch v {
		case "rule", "global", "direct":
			s.Mode = v
		default:
			return errors.New("mode 只能是 rule/global/direct")
		}
	}
	if v, ok := p["logLevel"].(string); ok {
		switch v {
		case "silent", "error", "warning", "info", "debug":
			s.LogLevel = v
		default:
			return errors.New("日志级别不合法")
		}
	}
	if v, ok := p["rulePreset"].(string); ok {
		switch v {
		case "cn-direct", "proxy-all":
			s.RulePreset = v
		default:
			return errors.New("规则预设不合法")
		}
	}
	if v, ok := p["allowLan"].(bool); ok {
		s.AllowLan = v
	}
	if v, ok := p["autoStart"].(bool); ok {
		s.AutoStart = v
	}
	if v, ok := p["blockQuic"].(bool); ok {
		s.BlockQuic = v
	}
	if v, ok := p["routerSelf"].(bool); ok {
		s.RouterSelf = v
	}
	if v, ok := p["sniffer"].(bool); ok {
		s.Sniffer = v
	}
	if v, ok := p["subInsecure"].(bool); ok {
		s.SubInsecure = v
	}
	if v, ok := p["subUA"].(string); ok {
		switch v {
		case "default", "curl", "v2rayn", "v2rayng", "shadowrocket", "custom":
			s.SubUA = v
		default:
			return errors.New("订阅 UA 预设不合法")
		}
	}
	if v, ok := p["subUACustom"].(string); ok {
		s.SubUACustom = strings.TrimSpace(v)
	}
	if v, ok := p["dnsEnable"].(bool); ok {
		s.DNSEnable = v
	}
	if v, ok := p["dnsMode"].(string); ok {
		switch v {
		case "redir-host", "fake-ip":
			s.DNSMode = v
		default:
			return errors.New("DNS 模式只能是 redir-host 或 fake-ip")
		}
	}
	if v, ok := p["dnsListen"].(string); ok {
		s.DNSListen = strings.TrimSpace(v)
	}
	if v, ok := p["dnsNameserver"].(string); ok {
		s.DNSNameserver = strings.TrimSpace(v)
	}
	if v, ok := p["dnsFallback"].(string); ok {
		s.DNSFallback = strings.TrimSpace(v)
	}
	if v, ok := p["dnsFakeIpRange"].(string); ok {
		s.DNSFakeIPRange = strings.TrimSpace(v)
	}
	if v, ok := p["ruleSourcePreset"].(string); ok {
		s.RuleSourcePreset = strings.TrimSpace(v)
	}
	if v, ok := p["ruleSourceURL"].(string); ok {
		s.RuleSourceURL = strings.TrimSpace(v)
	}
	if v, ok := p["ruleAutoUpdate"].(bool); ok {
		s.RuleAutoUpdate = v
	}
	if v, ok := p["ruleIntervalH"].(float64); ok {
		if v < 0 {
			return errors.New("规则更新间隔不能为负")
		}
		s.RuleIntervalH = int(v)
	}
	if v, ok := p["geoipEnable"].(bool); ok {
		s.GeoIPEnable = v
	}
	if v, ok := p["adBlock"].(bool); ok {
		s.AdBlock = v
	}
	if v, ok := p["subProxyMode"].(string); ok {
		switch v {
		case "auto", "direct", "proxy":
			s.SubProxyMode = v
		default:
			return errors.New("订阅下载方式不合法")
		}
	}
	if v, ok := p["panelPassword"].(string); ok {
		s.PanelPassword = strings.TrimSpace(v)
	}
	if v, ok := p["lanIf"].(string); ok && strings.TrimSpace(v) != "" {
		s.LanIf = strings.TrimSpace(v)
	}
	if v, ok := num(p["redirPort"]); ok {
		if v < 1 || v > 65535 {
			return errors.New("redir 端口越界")
		}
		s.RedirPort = v
	}
	if v, ok := num(p["mixedPort"]); ok {
		if v < 1 || v > 65535 {
			return errors.New("mixed 端口越界")
		}
		s.MixedPort = v
	}
	if v, ok := num(p["subInterval"]); ok {
		if v < 0 || v > 168 {
			return errors.New("订阅间隔需在 0-168 小时之间")
		}
		s.SubInterval = v
	}
	if v, ok := p["autoRestart"].(bool); ok {
		s.AutoRestart = v
	}
	if v, ok := num(p["restartEveryHours"]); ok {
		if v < 1 || v > 168 {
			return errors.New("重启间隔需在 1-168 小时之间")
		}
		s.RestartEveryHours = v
	}
	if v, ok := p["restartAt"].(string); ok {
		t := strings.TrimSpace(v)
		if t != "" && !restartAtPattern.MatchString(t) {
			return errors.New("定时重启时刻格式应为 HH:MM（如 04:30）")
		}
		s.RestartAt = t
	}
	if v, ok := num(p["autoIntervalSec"]); ok {
		if v < 30 || v > 3600 {
			return errors.New("自动选择测速间隔需在 30-3600 秒之间")
		}
		s.AutoIntervalSec = v
	}
	if v, ok := num(p["autoToleranceMs"]); ok {
		if v < 0 || v > 1000 {
			return errors.New("自动选择容差需在 0-1000 毫秒之间")
		}
		s.AutoToleranceMs = v
	}
	if s.RedirPort == s.MixedPort {
		return errors.New("redir 与 mixed 端口不能相同")
	}
	return nil
}

func num(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case int:
		return t, true
	}
	return 0, false
}
