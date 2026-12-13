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

func (kind ruleResource) signature(a *App) string {
	switch kind {
	case ruleGeoSite:
		if a.geoSiteReady() {
			return fileSignature(a.geoSitePath()) + "|" + fileSignature(a.geoSiteMetaPath()) + "|" + a.loadGeoMeta().Source
		}
	case ruleGeoIP:
		if a.geoIPReady() {
			return fileSignature(a.geoIPPath()) + "|" + fileSignature(a.geoIPMetaPath()) + "|" + a.loadGeoIPMeta().Source
		}
	case ruleAntiAd:
		if a.antiAdReady() {
			return fileSignature(a.antiAdPath()) + "|" + fileSignature(a.antiAdMetaPath()) + "|" + a.loadAntiAdMeta().Source
		}
	}
	return ""
}

func (r committedRuleResource) current(a *App) bool {
	return r.kind == 0 || (r.signature != "" && r.kind.signature(a) == r.signature)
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
		}
	})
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
