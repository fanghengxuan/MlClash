package main

import (
	"fmt"
	"strings"
	"sync"
)

type ruleResource uint8

const (
	ruleGeoSite ruleResource = 1 << iota
	ruleGeoIP
	ruleAntiAd
)

// 记录 Go 已交给本代的配置引用，供启动补齐去重。
func configuredRuleResources(rules []any) ruleResource {
	var resources ruleResource
	for _, rule := range rules {
		text, _ := rule.(string)
		switch {
		case strings.HasPrefix(text, "GEOSITE,"):
			resources |= ruleGeoSite
		case text == "GEOIP,CN,DIRECT":
			resources |= ruleGeoIP
		case text == "RULE-SET,anti-ad,REJECT":
			resources |= ruleAntiAd
		}
	}
	return resources
}

type committedRuleResource struct {
	kind      ruleResource
	signature string
}

type ruleResourceRuntime struct {
	Validated       bool
	Effective       bool
	RestartRequired bool
	State           string
}

func (kind ruleResource) signature(a *App) string {
	switch kind {
	case ruleGeoSite:
		if a.geoSiteReady() {
			if generation, present, valid := atomicManifestGeneration(a.geoSitePath()); present {
				if valid {
					return "manifest:" + generation
				}
				return ""
			}
			return fileSignature(a.geoSitePath()) + "|" + fileSignature(a.geoSiteMetaPath()) + "|" + a.loadGeoMeta().Source
		}
	case ruleGeoIP:
		if a.geoIPReady() {
			if generation, present, valid := atomicManifestGeneration(a.geoIPPath()); present {
				if valid {
					return "manifest:" + generation
				}
				return ""
			}
			return fileSignature(a.geoIPPath()) + "|" + fileSignature(a.geoIPMetaPath()) + "|" + a.loadGeoIPMeta().Source
		}
	case ruleAntiAd:
		if a.antiAdReady() {
			if generation, present, valid := atomicManifestGeneration(a.antiAdPath()); present {
				if valid {
					return "manifest:" + generation
				}
				return ""
			}
			return fileSignature(a.antiAdPath()) + "|" + fileSignature(a.antiAdMetaPath()) + "|" + a.loadAntiAdMeta().Source
		}
	}
	return ""
}

func (r committedRuleResource) current(a *App) bool {
	return r.kind == 0 || (r.signature != "" && r.kind.signature(a) == r.signature)
}

// recordLoadedResourcesLocked snapshots the committed generations consumed by
// a newly started kernel. Ordinary config reloads must not call this: mihomo
// keeps Geo matcher caches, so a config PUT does not prove fresh data was read.
func (e *Engine) recordLoadedResourcesLocked(resources ruleResource) {
	e.loadedResourceSignatures = e.resourceSignatures(resources)
}

func (e *Engine) resourceSignatures(resources ruleResource) map[ruleResource]string {
	loaded := make(map[ruleResource]string)
	for _, kind := range []ruleResource{ruleGeoSite, ruleGeoIP, ruleAntiAd} {
		if resources&kind == 0 {
			continue
		}
		if signature := kind.signature(e.app); signature != "" {
			loaded[kind] = signature
		}
	}
	return loaded
}

func (a *App) ruleResourceRuntime(kind ruleResource) ruleResourceRuntime {
	current := kind.signature(a)
	if current == "" {
		return ruleResourceRuntime{State: "not_ready"}
	}
	if a.engine == nil {
		return ruleResourceRuntime{Validated: true, State: "kernel_stopped"}
	}
	a.engine.mu.Lock()
	running := a.engine.runningLocked()
	configured := a.engine.configuredResources&kind != 0
	loaded := a.engine.loadedResourceSignatures[kind]
	a.engine.mu.Unlock()
	switch {
	case !running:
		return ruleResourceRuntime{Validated: true, State: "kernel_stopped"}
	case !configured:
		return ruleResourceRuntime{Validated: true, State: "not_configured"}
	case loaded == "":
		// A running kernel with no recorded generation cannot be assumed to
		// have loaded the file currently on disk.
		return ruleResourceRuntime{Validated: true, RestartRequired: true, State: "unknown"}
	case loaded == current:
		return ruleResourceRuntime{Validated: true, Effective: true, State: "effective"}
	default:
		return ruleResourceRuntime{Validated: true, RestartRequired: true, State: "restart_required"}
	}
}

func addRuleResourceRuntime(st map[string]any, runtime ruleResourceRuntime) {
	st["downloadValidated"] = runtime.Validated
	st["effective"] = runtime.Effective
	st["restartRequired"] = runtime.RestartRequired
	st["runtimeState"] = runtime.State
}

func (a *App) ensureRuleResourceAsync(ticket engineTicket, kind ruleResource, name, label string, mu *sync.Mutex, ensureLocked func(bool) error) {
	if kind.signature(a) != "" {
		return
	}
	a.bgTasks.Add(1)
	safeGo(name, func() {
		defer a.bgTasks.Done()

		// 只有本任务实际完成的就绪提交能发起补交，已被其他作者补齐则退出。
		resource, err := func() (committedRuleResource, error) {
			mu.Lock()
			defer mu.Unlock()
			if kind.signature(a) != "" {
				return committedRuleResource{}, nil
			}
			if err := ensureLocked(false); err != nil {
				return committedRuleResource{}, err
			}
			return committedRuleResource{kind, kind.signature(a)}, nil
		}()
		if err != nil {
			a.addLog("warning", fmt.Sprintf("%s初始化失败：%v", label, err))
			return
		}
		if resource.signature == "" || a.engine == nil {
			return
		}
		if _, err := a.engine.reloadResource(ticket, resource); err != nil {
			a.addLog("warning", fmt.Sprintf("%s已就绪，但热重载失败：%v", label, err))
			return
		}
		a.logRuleResourceRuntime(kind, label)
	})
}

func (a *App) logRuleResourceRuntime(kind ruleResource, label string) {
	runtime := a.ruleResourceRuntime(kind)
	switch runtime.State {
	case "effective":
		a.addLog("info", label+"文件已下载并通过校验，运行内核已加载新规则")
	case "restart_required":
		a.addLog("warning", label+"文件已下载并通过校验，但运行内核仍使用旧缓存；需要重启内核后才会生效，本次未自动重启内核")
	case "unknown":
		a.addLog("warning", label+"文件已下载并通过校验，但无法证明运行内核已加载当前代；需要重启内核后才可确认生效，本次未自动重启内核")
	case "kernel_stopped":
		a.addLog("info", label+"文件已下载并通过校验；内核当前未运行，下次启动时加载")
	case "not_configured":
		a.addLog("info", label+"文件已下载并通过校验；当前运行配置未使用该规则，未立即生效")
	}
}

// reloadResource 为已完成的资源补齐发起一次当前代申请。最多跨越一次
// 工作核登记，沿途出现 Stop、关闭准入或资源更替时丢弃该申请。
func (e *Engine) reloadResource(original engineTicket, resource committedRuleResource) (engineAction, error) {
	e.life.Lock()
	defer e.life.Unlock()

	e.mu.Lock()
	current := e.ticketLocked()
	sameOrNext := current == original ||
		(current.gen == original.gen+1 && current.stopSeq == original.stopSeq &&
			(current.intent == original.intent || current.intent == original.intent+1))
	allowed := !original.duringStop && sameOrNext && e.readyLocked(current)
	alreadyConfigured := e.configuredResources&resource.kind != 0
	e.mu.Unlock()
	if !allowed || alreadyConfigured {
		return actionSkipped, nil
	}
	return e.reloadLocked(current, false, resource)
}
