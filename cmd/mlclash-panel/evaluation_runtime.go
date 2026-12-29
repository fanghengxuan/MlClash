package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const evaluationRiskLifetime = 7 * 24 * time.Hour

type evaluationRisk struct {
	Level  string `json:"level"`
	Region string `json:"region,omitempty"`
	At     int64  `json:"at"`
}

type evaluationNode struct {
	id   uint64
	name string
}

type evaluationSlotInfo struct {
	quotaIndex uint8
	period     uint8
	zone       *time.Location
}

func evaluationPeriod(cfg evaluationConfig, now time.Time) evaluationSlotInfo {
	zone := time.FixedZone("scenario", cfg.UTCOffset*60)
	t := now.In(zone)
	index := (t.Hour()*4 + t.Minute()/15 - cfg.PeakHour*4 + 96) % 96
	out := evaluationSlotInfo{quotaIndex: uint8(index), zone: zone}
	if index < 16 {
		out.period = evaluationPeak
	}
	return out
}

func (a *App) evaluationNodes() ([]evaluationNode, error) {
	providers, err := a.clash.Providers()
	if err != nil {
		return nil, err
	}
	a.mu.RLock()
	enabled := make(map[string]bool, len(a.subs))
	for _, sub := range a.subs {
		enabled[sub.ID] = sub.Enabled
	}
	a.mu.RUnlock()

	var nodes []evaluationNode
	names := make(map[string]int)
	for id, provider := range providers {
		if !enabled[id] || !fileExists(a.providerPath(id)) {
			continue
		}
		// Conservatively invalidate the provider when its actual bytes change.
		hash := fileSHA256(a.providerPath(id))
		if hash == "" {
			continue
		}
		for _, proxy := range provider.Proxies {
			if proxy.Name == "" || isPseudoProxy(proxy.Type) || isGroupType(proxy.Type) {
				continue
			}
			names[proxy.Name]++
			key := a.evaluation.digest([]byte(id), []byte(hash), []byte(proxy.Name))
			nodes = append(nodes, evaluationNode{key, proxy.Name})
		}
	}
	nodes = filterEvaluationNodes(nodes, names)
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].id < nodes[j].id })
	if len(nodes) > 63 {
		return nil, errors.New("场景支持最多 63 个可唯一识别的节点")
	}
	return nodes, nil
}

func filterEvaluationNodes(nodes []evaluationNode, names map[string]int) []evaluationNode {
	valid := nodes[:0]
	for _, node := range nodes {
		if names[node.name] == 1 && node.id != 0 {
			valid = append(valid, node)
		}
	}
	return valid
}

func (r *evaluationRuntime) riskFor(node uint64, now time.Time) evaluationRisk {
	r.mu.Lock()
	defer r.mu.Unlock()
	value := r.risk[node]
	age := now.Sub(time.Unix(value.At, 0))
	if age < 0 || age >= evaluationRiskLifetime {
		return evaluationRisk{}
	}
	return value
}

func (r *evaluationRuntime) eligible(node uint64, cfg evaluationConfig, now time.Time) bool {
	risk := r.riskFor(node, now)
	return (risk.Level == "good" || risk.Level == "normal") && (cfg.Region == "" || risk.Region == cfg.Region)
}

func parseEvaluationRisk(response []byte) (evaluationRisk, bool) {
	var value struct {
		IP         string
		Proxy      *bool `json:"is_proxy"`
		VPN        *bool `json:"is_vpn"`
		Tor        *bool `json:"is_tor"`
		Datacenter bool  `json:"is_datacenter"`
		Location   struct {
			Country string `json:"country_code"`
		}
	}
	if json.Unmarshal(response, &value) != nil || value.IP == "" || value.Proxy == nil || value.VPN == nil || value.Tor == nil {
		return evaluationRisk{}, false
	}
	result := evaluationRisk{Level: "good", Region: strings.ToUpper(value.Location.Country)}
	if *value.Proxy || *value.VPN || *value.Tor {
		result.Level = "risky"
	} else if value.Datacenter {
		result.Level = "normal"
	}
	return result, true
}

func (a *App) evaluationLease(ctx context.Context, name string, probe func(engineTicket, int)) bool {
	if ctx.Err() != nil || !a.evaluationProbeLock.TryLock() {
		return false
	}
	defer a.evaluationProbeLock.Unlock()
	e := a.engine
	if !e.life.TryLock() {
		return false
	}
	defer e.life.Unlock()
	ticket := e.ticket()
	if !e.ready(ticket) || !a.canScanQualityPort() {
		return false
	}
	if a.clash.Select(groupQuality, name) != nil {
		return false
	}
	proxies, err := a.clash.Proxies()
	if err != nil || proxies[groupQuality].Now != name || !e.ready(ticket) {
		return false
	}
	probe(ticket, a.qualityPortNum)
	return true
}

func (a *App) publishEvaluationRisk(nodes []evaluationNode, now time.Time) {
	legacy := a.qualitySnapshot()
	items := make(map[string]NodeQuality, len(nodes))
	riskChanged := false
	dataChanged := len(legacy) != len(nodes)
	for _, node := range nodes {
		risk := a.evaluation.riskFor(node.id, now)
		old := legacy[node.name]
		switch {
		case risk.Level != "":
			items[node.name] = NodeQuality{Level: risk.Level, At: risk.At, EvidenceIdentity: strconv.FormatUint(node.id, 16)}
		case old.EvidenceIdentity == "" && old.Level != "":
			items[node.name] = old
		default:
			items[node.name] = NodeQuality{Level: "unknown"}
		}
		next := items[node.name]
		riskChanged = riskChanged || (old.Level == "risky") != (next.Level == "risky")
		dataChanged = dataChanged || old != next
	}
	if !dataChanged {
		return
	}
	for name, old := range legacy {
		if _, exists := items[name]; !exists && old.Level == "risky" {
			riskChanged = true
		}
	}
	a.qualityMu.Lock()
	a.quality = qualityStore{UpdatedAt: now.Unix(), Items: items}
	a.saveQualityLocked()
	a.qualityMu.Unlock()
	if riskChanged {
		_ = a.appReload(a.applyTicket())
	}
}

func (a *App) collectEvaluationRisk(ctx context.Context, node evaluationNode, now time.Time, slot evaluationSlotInfo) {
	r := a.evaluation
	if !r.history.reserveRiskClass(now, slot.quotaIndex) {
		return
	}
	target, _ := url.Parse("https://api.ipapi.is/")
	a.evaluationLease(ctx, node.name, func(ticket engineTicket, port int) {
		response, err := a.evaluationProbe(ctx, ticket, port, node.name, target, target.Hostname(), 8192)
		if err != nil || response.status != 200 {
			return
		}
		risk, ok := parseEvaluationRisk(response.body)
		if !ok {
			return
		}
		risk.At = now.Unix()
		r.mu.Lock()
		_, known := r.risk[node.id]
		if known || len(r.risk) < 63 {
			r.risk[node.id] = risk
		}
		r.mu.Unlock()
	})
}

func trustedEvaluationTarget(target *url.URL) bool {
	switch target.String() {
	case "https://github.com/robots.txt", "https://www.google.com/generate_204":
		return true
	default:
		return false
	}
}

func (a *App) collectEvaluationPair(ctx context.Context, cfg evaluationConfig, node evaluationNode, target evaluationTarget, slot evaluationSlotInfo, class evaluationClass) bool {
	r := a.evaluation
	now := time.Now()
	id, ok := r.history.reserveClass(now, node.id, r.targetID(cfg, target), class, slot.quotaIndex, slot.period)
	if !ok {
		return false
	}
	var obs evaluationResult
	host, _ := url.Parse(target.URL)
	a.evaluationLease(ctx, node.name, func(ticket engineTicket, port int) {
		dns := &url.URL{Scheme: "https", Host: "dns.google", Path: "/resolve"}
		dns.RawQuery = url.Values{"name": {host.Hostname()}, "type": {"A"}}.Encode()
		result, err := a.evaluationProbe(ctx, ticket, port, node.name, dns, dns.Hostname(), 8192)
		addr, resolved := parseEvaluationDNS(result.body)
		switch {
		case errors.Is(err, errEvaluationAttribution):
		case err != nil || result.status != 200 || !resolved:
			obs.DNS = evaluationFailed
		default:
			obs.DNS = evaluationSucceeded
		}
		connect := host.Hostname()
		if !trustedEvaluationTarget(host) {
			if !resolved {
				return
			}
			connect = addr
		}
		result, err = a.evaluationProbe(ctx, ticket, port, node.name, host, connect, 0)
		if errors.Is(err, errEvaluationAttribution) {
			return
		}
		obs.TLS, obs.HTTPS = result.tls, result.https
		obs.TTFBMillis, obs.TotalMillis, obs.HTTPStatus = result.ttfb, result.total, result.status
		if result.status != 0 {
			obs.HTTP = evaluationFailed
			obs.HTTPS = evaluationFailed
			if result.status == target.Status {
				obs.HTTP, obs.HTTPS = evaluationSucceeded, evaluationSucceeded
			}
		}
	})
	r.history.finish(id, obs)
	if obs.HTTPS == evaluationUnknown || obs.DNS == evaluationUnknown {
		a.addLog("warning", "节点评估有未能归因的连接，保留未知并在独立周期复验")
	}
	return true
}

type evaluationResourceState struct {
	total, idle uint64
	good        int
	ready       bool
}

func (s *evaluationResourceState) update(a *App) bool {
	available := int64(0)
	if info, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(info), "\n") {
			if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "MemAvailable:" {
				available, _ = strconv.ParseInt(fields[1], 10, 64)
				break
			}
		}
	}
	info, err := os.ReadFile("/proc/stat")
	if err != nil {
		s.good, s.ready = 0, false
		return false
	}
	fields := strings.Fields(strings.SplitN(string(info), "\n", 2)[0])
	if len(fields) < 9 || fields[0] != "cpu" {
		s.good, s.ready = 0, false
		return false
	}
	var total, idle uint64
	for i, field := range fields[1:9] {
		n, _ := strconv.ParseUint(field, 10, 64)
		total += n
		if i == 3 || i == 4 {
			idle += n
		}
	}
	delta, idleDelta := total-s.total, idle-s.idle
	valid := s.total != 0 && total > s.total && idle >= s.idle && idleDelta <= delta
	s.total, s.idle = total, idle
	busy := uint64(100)
	if valid {
		busy = (delta - idleDelta) * 100 / delta
	}
	fd := a.readMihomoFDStatus(a.engine.PID())
	if !valid || fd.UsageRatio == nil || *fd.UsageRatio >= 0.70 || busy >= 75 ||
		available < 48*1024 || freeSpace(a.dataDir) < 8<<20 || !a.engine.ready(a.engine.ticket()) {
		s.good, s.ready = 0, false
		return false
	}
	if available >= 64*1024 && busy < 60 && *fd.UsageRatio < 0.60 && freeSpace(a.dataDir) >= 10<<20 {
		s.good = min(s.good+1, 3)
		s.ready = s.ready || s.good == 3
	} else {
		s.good = 0
	}
	return s.ready
}

func (r *evaluationRuntime) updateResources(a *App) bool {
	r.resourceMu.Lock()
	defer r.resourceMu.Unlock()
	return r.resource.update(a)
}

func (r *evaluationRuntime) resourcesReady() bool {
	r.resourceMu.Lock()
	defer r.resourceMu.Unlock()
	return r.resource.ready
}

func (a *App) evaluationLoop() {
	r := a.evaluation
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var lastSlot, checkpoint time.Time
	for {
		select {
		case <-a.engine.stopWatch:
			return
		case now := <-ticker.C:
			currentSlot := now.Truncate(evaluationSlot)
			if !r.snapshot().Enabled || !r.updateResources(a) || !currentSlot.After(lastSlot) {
				continue
			}
			lastSlot = currentSlot
			if !r.history.hasIDBlock() {
				if err := r.history.allocateIDBlock(a.evaluationPath("sequence")); err != nil {
					a.addLog("warning", "节点评估暂缓：证据号段无法持久化")
					continue
				}
			}
			a.runEvaluationSlot(now)
			if now.Sub(checkpoint) >= time.Hour {
				if err := a.checkpointEvaluation(now); err != nil {
					a.addLog("warning", "节点评估暂停：检查点写入失败")
					r.resourceMu.Lock()
					r.resource.ready, r.resource.good = false, 0
					r.resourceMu.Unlock()
				} else {
					checkpoint = now
				}
			}
		}
	}
}

func (h *evaluationHistory) hasIDBlock() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.idCeiling != 0 && h.nextID < h.idCeiling
}

func (a *App) checkpointEvaluation(now time.Time) error {
	r := a.evaluation
	if err := r.history.checkpoint(a.evaluationPath("history"), now); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := writeJSONAtomic(a.evaluationPath("risk.json"), r.risk); err != nil {
		return fmt.Errorf("保存风险结果: %w", err)
	}
	return nil
}
