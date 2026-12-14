package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// anti-AD 增强广告列表：mihomo 原生 mrs（约 0.85MB，约 10 万条域名）。
// 与 geosite.dat 的 category-ads-all 相比覆盖更广，但可能误杀，默认关闭。
const (
	antiAdFileName = "anti-ad.mrs"
	antiAdMetaName = "anti-ad.json"
	antiAdProbe    = ".anti-ad-probe.json"
	antiAdMinBytes = 128 << 10
	antiAdMaxBytes = 8 << 20
)

var antiAdURLs = []string{
	"https://anti-ad.net/mihomo.mrs",
	"https://raw.githubusercontent.com/privacy-protection-tools/anti-ad.github.io/master/docs/mihomo.mrs",
	"https://cdn.jsdelivr.net/gh/privacy-protection-tools/anti-ad.github.io@master/docs/mihomo.mrs",
}

type AntiAdMeta struct {
	UpdatedAt int64  `json:"updatedAt"`
	Source    string `json:"source"`
	Size      int64  `json:"size"`
}

func (a *App) antiAdPath() string     { return filepath.Join(a.dataDir, "rules", antiAdFileName) }
func (a *App) antiAdMetaPath() string { return filepath.Join(a.dataDir, "rules", antiAdMetaName) }

func (a *App) loadAntiAdMeta() AntiAdMeta {
	var m AntiAdMeta
	if b, err := os.ReadFile(a.antiAdMetaPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func (a *App) antiAdReady() bool {
	fi, err := os.Stat(a.antiAdPath())
	if err != nil || fi.IsDir() || fi.Size() < antiAdMinBytes || fi.Size() > antiAdMaxBytes {
		return false
	}
	if _, present, valid := atomicManifestGeneration(a.antiAdPath()); present {
		return valid
	}
	m := a.loadAntiAdMeta()
	return m.UpdatedAt > 0 && m.Size == fi.Size()
}

func (a *App) antiAdStatus() map[string]any {
	fi, err := os.Stat(a.antiAdPath())
	m := a.loadAntiAdMeta()
	st := map[string]any{
		"present":   err == nil && !fi.IsDir(),
		"ready":     a.antiAdReady(),
		"size":      m.Size,
		"updatedAt": m.UpdatedAt,
		"source":    m.Source,
	}
	if err == nil && !fi.IsDir() {
		st["size"] = fi.Size()
	}
	addRuleResourceRuntime(st, a.ruleResourceRuntime(ruleAntiAd))
	return st
}

// validateAntiAd 用最小配置让内核真正加载 mrs 规则集。
func (a *App) validateAntiAd() error {
	return a.validateAntiAdFile(a.antiAdPath())
}

func (a *App) validateAntiAdFile(candidate string) error {
	probe := map[string]any{
		"mixed-port":          0,
		"redir-port":          0,
		"allow-lan":           false,
		"mode":                "rule",
		"log-level":           "error",
		"external-controller": "127.0.0.1:19098",
		"rule-providers": map[string]any{
			"anti-ad": map[string]any{
				"type":     "file",
				"behavior": "domain",
				"format":   "mrs",
				"path":     candidate,
			},
		},
		"rules": []any{"RULE-SET,anti-ad,REJECT", "MATCH,DIRECT"},
	}
	probePath := filepath.Join(a.dataDir, "rules", antiAdProbe)
	defer os.Remove(probePath)
	if err := writeJSONAtomic(probePath, probe); err != nil {
		return err
	}
	out, err := run(90*time.Second, a.mihomoPath, "-t", "-d", a.dataDir, "-f", probePath)
	if err != nil {
		return fmt.Errorf("anti-AD 规则校验失败：%s", tail(out, 400))
	}
	return nil
}

// EnsureAntiAd 下载并校验 anti-AD mrs。force=false 时已有有效文件直接返回；
// 下载/校验失败时保留旧文件，不影响现有规则。
func (a *App) EnsureAntiAd(force bool) error {
	a.antiAdMu.Lock()
	defer a.antiAdMu.Unlock()
	return a.ensureAntiAdLocked(force)
}

func (a *App) ensureAntiAdLocked(force bool) error {
	path := a.antiAdPath()
	fi, statErr := os.Stat(path)
	hasFile := statErr == nil && !fi.IsDir() && fi.Size() >= antiAdMinBytes && fi.Size() <= antiAdMaxBytes

	if !force && a.antiAdReady() {
		return nil
	}
	if !force && hasFile {
		a.prog("antiad", "增强广告规则", "check", "校验已有 anti-AD 规则…", false, false)
		if err := a.validateAntiAd(); err == nil {
			body, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			metaBody, marshalErr := json.Marshal(AntiAdMeta{UpdatedAt: fi.ModTime().Unix(), Source: "本地已有文件", Size: fi.Size()})
			if marshalErr != nil {
				return marshalErr
			}
			if err := publishValidatedFile(a.dataDir, path, body, 0o644, a.antiAdReady, func(string) ([]atomicSidecar, error) {
				return []atomicSidecar{{path: a.antiAdMetaPath(), body: metaBody, perm: 0o644}}, nil
			}); err != nil {
				return fmt.Errorf("提交已有 anti-AD 代失败: %v", err)
			}
			return nil
		} else {
			a.addLog("warning", "已有 anti-AD 规则校验失败，尝试重新下载："+err.Error())
		}
	}

	a.prog("antiad", "增强广告规则", "connect", "开始下载 anti-AD 增强广告规则…", false, false)
	var lastErr error
	for _, src := range antiAdURLs {
		body, err := a.fetchGeoBytesLimit(src, antiAdMaxBytes)
		if err != nil {
			lastErr = err
			continue
		}
		if len(body) < antiAdMinBytes || len(body) > antiAdMaxBytes {
			lastErr = fmt.Errorf("%s: 文件大小异常 %d", src, len(body))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("创建规则目录失败: %v", err)
		}
		metaBody, _ := json.Marshal(AntiAdMeta{UpdatedAt: time.Now().Unix(), Source: src, Size: int64(len(body))})
		err = publishValidatedFile(a.dataDir, path, body, 0o644, a.antiAdReady, func(candidate string) ([]atomicSidecar, error) {
			if err := a.validateAntiAdFile(candidate); err != nil {
				return nil, err
			}
			return []atomicSidecar{{path: a.antiAdMetaPath(), body: metaBody, perm: 0o644}}, nil
		})
		if err != nil {
			lastErr = err
			continue
		}
		a.prog("antiad", "增强广告规则", "done", "增强广告规则文件已下载并通过校验", true, false)
		a.addLog("info", fmt.Sprintf("增强广告规则已下载并通过校验（来源 %s，%d 字节）", src, len(body)))
		return nil
	}
	msg := "下载失败"
	if lastErr != nil {
		msg += "：" + lastErr.Error()
	}
	a.prog("antiad", "增强广告规则", "error", msg, true, true)
	return fmt.Errorf("增强广告规则%s", msg)
}

// ensureAntiAdAsync 在后台补齐 anti-AD 规则，完成后向申请代提交重载。
func (a *App) ensureAntiAdAsync(ticket engineTicket) {
	a.ensureRuleResourceAsync(ticket, ruleAntiAd, "anti-ad-init", "增强广告规则", &a.antiAdMu, a.ensureAntiAdLocked)
}

// antiAdDue 与规则集共用自动更新开关与间隔。
func (a *App) antiAdDue() bool {
	a.mu.RLock()
	enabled := a.settings.AdBlock
	auto := a.settings.RuleAutoUpdate
	hours := a.settings.RuleIntervalH
	a.mu.RUnlock()
	if !enabled || !auto {
		return false
	}
	if hours <= 0 {
		hours = 24
	}
	m := a.loadAntiAdMeta()
	if m.UpdatedAt == 0 {
		return true
	}
	return time.Since(time.Unix(m.UpdatedAt, 0)) >= time.Duration(hours)*time.Hour
}
