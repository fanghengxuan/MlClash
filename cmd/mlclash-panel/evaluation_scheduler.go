package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

const evaluationRound = 2 * evaluationSlot

func (a *App) runEvaluationSlot(now time.Time) {
	r := a.evaluation
	cfg := r.snapshot()
	nodes, err := a.evaluationNodes()
	if err != nil || len(nodes) == 0 || len(cfg.Targets) == 0 {
		return
	}
	proxies, err := a.clash.Proxies()
	if err != nil {
		return
	}
	current := findEvaluationNode(nodes, proxies[groupEvaluation].Now)
	if proxies[groupMain].Now != groupEvaluation {
		current = evaluationNode{}
	}
	slot := evaluationPeriod(cfg, now)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r.mu.Lock()
	valid := make(map[uint64]bool, len(nodes))
	for _, node := range nodes {
		valid[node.id] = true
	}
	for id := range r.risk {
		if !valid[id] {
			delete(r.risk, id)
		}
	}
	r.mu.Unlock()

	target := cfg.Targets[int(slot.quotaIndex)%len(cfg.Targets)]
	targetID := r.targetID(cfg, target)
	rows := r.history.samples(now)
	eligible := r.evaluationEligible(nodes, cfg, now)
	stats := evaluateSamples(rows, slot.zone)
	targets := r.evaluationTargetIDs(cfg)
	challenger := chooseEvaluationNode(eligible, current.id, stats, targets)
	used := make(map[uint64]bool)
	sample := func(node evaluationNode, class evaluationClass) bool {
		if node.id == 0 || used[node.id] || ctx.Err() != nil || time.Now().Truncate(evaluationSlot) != now.Truncate(evaluationSlot) {
			return false
		}
		if !a.collectEvaluationPair(ctx, cfg, node, target, slot, class) {
			return false
		}
		used[node.id] = true
		return true
	}
	if current.id != 0 {
		sample(current, evaluationReserve)
	}
	if challenger.id != 0 {
		sample(challenger, evaluationQualify)
	}
	// A control node independent of both routes gives the fault path a fresh
	// comparison without spending the fair exploration allocation.
	if current.id != 0 && challenger.id != 0 {
		for _, control := range eligible {
			if control.id != current.id && control.id != challenger.id && sample(control, evaluationQualify) {
				break
			}
		}
	}
	explore := evaluationLeastSampled(nodes, rows, targetID, slot.period)
	for _, node := range explore {
		if !used[node.id] && !sample(node, evaluationExplore) {
			break
		}
	}
	cohort := evaluationCohort(eligible, current, challenger, now)
	for _, node := range evaluationLeastSampled(cohort, rows, targetID, slot.period) {
		if !used[node.id] && !sample(node, evaluationQualify) {
			break
		}
	}
	// Until a candidate is active, all reserved opportunities can seed
	// reputation. Thereafter the active pair is charged first.
	sort.SliceStable(nodes, func(i, j int) bool {
		ri, rj := r.riskFor(nodes[i].id, now), r.riskFor(nodes[j].id, now)
		return ri.At < rj.At
	})
	for visited, node := range nodes {
		if visited >= 2 || ctx.Err() != nil || time.Now().Truncate(evaluationSlot) != now.Truncate(evaluationSlot) {
			break
		}
		risk := r.riskFor(node.id, now)
		if risk.At == 0 || now.Sub(time.Unix(risk.At, 0)) >= evaluationRiskLifetime/2 {
			a.collectEvaluationRisk(ctx, node, now, slot)
		}
	}
	if r.snapshot().Revision == cfg.Revision {
		a.publishEvaluationRisk(nodes, now)
	}
	if current.id != 0 && challenger.id != 0 && slot.quotaIndex%2 == 1 {
		a.evaluateSwitch(cfg, current, challenger, eligible, slot.zone, now, now.Truncate(evaluationSlot).Add(-evaluationSlot))
	}
}

func (r *evaluationRuntime) evaluationTargetIDs(cfg evaluationConfig) []uint32 {
	targets := make([]uint32, 0, len(cfg.Targets))
	for _, target := range cfg.Targets {
		targets = append(targets, r.targetID(cfg, target))
	}
	return targets
}

func (r *evaluationRuntime) evaluationEligible(nodes []evaluationNode, cfg evaluationConfig, now time.Time) []evaluationNode {
	var eligible []evaluationNode
	for _, node := range nodes {
		if r.eligible(node.id, cfg, now) {
			eligible = append(eligible, node)
		}
	}
	return eligible
}

func findEvaluationNode(nodes []evaluationNode, name string) evaluationNode {
	for _, node := range nodes {
		if node.name == name {
			return node
		}
	}
	return evaluationNode{}
}

func evaluationLeastSampled(nodes []evaluationNode, rows []evaluationSample, target uint32, period uint8) []evaluationNode {
	type record struct {
		count int
		at    int64
	}
	counts := make(map[uint64]record)
	for _, row := range rows {
		if row.Period == period && row.Target == target {
			entry := counts[row.Node]
			entry.count++
			entry.at = max(entry.at, row.At)
			counts[row.Node] = entry
		}
	}
	result := append([]evaluationNode(nil), nodes...)
	sort.SliceStable(result, func(i, j int) bool {
		x, y := counts[result[i].id], counts[result[j].id]
		if x.count != y.count {
			return x.count < y.count
		}
		return x.at < y.at
	})
	return result
}

func evaluationCohort(nodes []evaluationNode, current, challenger evaluationNode, now time.Time) []evaluationNode {
	out := make([]evaluationNode, 0, 15)
	if current.id != 0 {
		out = append(out, current)
	}
	if challenger.id != 0 && challenger.id != current.id {
		out = append(out, challenger)
	}
	if len(nodes) == 0 {
		return out
	}
	first := int(now.Unix()/int64(evaluationRetention/time.Second)) % len(nodes)
	for i := 0; i < len(nodes) && len(out) < cap(out); i++ {
		node := nodes[(first+i)%len(nodes)]
		if node.id != current.id && node.id != challenger.id {
			out = append(out, node)
		}
	}
	return out
}

func chooseEvaluationNode(nodes []evaluationNode, exclude uint64, stats evaluationStats, targets []uint32) evaluationNode {
	var best evaluationNode
	var bestScore evaluationScore
	for _, node := range nodes {
		score, ok := stats.score(node.id, targets)
		if node.id == exclude || !ok {
			continue
		}
		if best.id == 0 || bestScore.minimum.lower(score.minimum) ||
			(!score.minimum.lower(bestScore.minimum) && score.worst < bestScore.worst) {
			best, bestScore = node, score
		}
	}
	return best
}

func evaluationRoundSample(stats evaluationStats, node uint64, target uint32, round time.Time) evaluationSample {
	for at := round.Add(evaluationSlot); !at.Before(round); at = at.Add(-evaluationSlot) {
		if sample := stats.windows[node][target][at]; sample.ID != 0 {
			return sample
		}
	}
	return evaluationSample{}
}

func evaluationRoundEvidence(stats evaluationStats, current, candidate uint64, targets []uint32, controls []evaluationNode, round time.Time) ([]uint64, uint32, bool) {
	var normal []uint64
	for _, target := range targets {
		from := evaluationRoundSample(stats, current, target, round)
		to := evaluationRoundSample(stats, candidate, target, round)
		if from.HTTPS == evaluationFailed && to.HTTPS == evaluationSucceeded && to.DNS == evaluationSucceeded {
			for _, node := range controls {
				if node.id == current || node.id == candidate {
					continue
				}
				control := evaluationRoundSample(stats, node.id, target, round)
				if control.HTTPS == evaluationSucceeded && control.DNS == evaluationSucceeded {
					return []uint64{from.ID, to.ID, control.ID}, target, true
				}
			}
		}
		if from.HTTPS == evaluationSucceeded && to.HTTPS == evaluationSucceeded &&
			from.DNS == evaluationSucceeded && to.DNS == evaluationSucceeded {
			normal = append(normal, from.ID, to.ID)
		}
	}
	if len(normal) != len(targets)*2 {
		return nil, 0, false
	}
	return normal, 0, false
}

func (a *App) evaluateSwitch(cfg evaluationConfig, current, candidate evaluationNode, controls []evaluationNode, zone *time.Location, now, round time.Time) {
	a.evaluationSelection.Lock()
	defer a.evaluationSelection.Unlock()
	r := a.evaluation
	stats := evaluateSamples(r.history.samples(time.Now()), zone)
	targets := r.evaluationTargetIDs(cfg)
	best, valid := stats.score(candidate.id, targets)
	if !valid || !r.eligible(candidate.id, cfg, now) {
		return
	}
	ids, target, fault := evaluationRoundEvidence(stats, current.id, candidate.id, targets, controls, round)
	if !fault {
		old, ok := stats.score(current.id, targets)
		if len(ids) == 0 || !ok || !evaluationBetter(best, old, targets) {
			r.streak = evaluationStreak{slot: round}
			return
		}
	}
	if active := r.snapshot(); active.Revision != cfg.Revision || !active.Enabled {
		return
	}
	state, err := loadEvaluationSwitch(a.evaluationPath("switch.json"), now)
	if err != nil || now.Unix() < state.Started || (now.Unix() < state.HoldUntil && (!fault || state.Fault || state.Recovered)) {
		return
	}
	if !r.streak.add(current.id, candidate.id, target, fault, round, ids) {
		return
	}
	err = a.commitManagedSelection(current, candidate, r.streak.evidence, fault, now)
	r.streak = evaluationStreak{slot: round}
	if err != nil {
		a.addLog("warning", "场景自动切换未确认："+err.Error())
		return
	}
	a.addLog("info", "场景自动切换已确认")
}

func (a *App) commitManagedSelection(current, candidate evaluationNode, evidence []uint64, fault bool, now time.Time) error {
	e := a.engine
	if !e.life.TryLock() {
		return errEngineRevoked
	}
	defer e.life.Unlock()
	ticket := e.ticket()
	if !e.ready(ticket) {
		return errEngineRevoked
	}
	groups, err := a.clash.Proxies()
	if err != nil {
		return err
	}
	if current.id != 0 && (groups[groupMain].Now != groupEvaluation || groups[groupEvaluation].Now != current.name) {
		return errors.New("主组或场景节点已由用户调整")
	}
	nodes, err := a.evaluationNodes()
	if err != nil || findEvaluationNode(nodes, candidate.name).id != candidate.id ||
		!a.evaluation.eligible(candidate.id, a.evaluation.snapshot(), now) {
		return errors.New("候选身份或风险证据已变化")
	}
	if err := a.evaluation.history.checkpoint(a.evaluationPath("history"), now); err != nil {
		return err
	}
	return commitEvaluationSwitch(a.evaluationPath("switch.json"), current.id, candidate.id, evidence, fault, now, func() error {
		if !e.ready(ticket) {
			return errEngineRevoked
		}
		if err := a.clash.Select(groupEvaluation, candidate.name); err != nil {
			return err
		}
		updated, err := a.clash.Proxies()
		if err != nil || updated[groupEvaluation].Now != candidate.name {
			return fmt.Errorf("内核未确认场景节点")
		}
		return nil
	})
}

func (a *App) activateEvaluation() error {
	r := a.evaluation
	if r == nil || !r.snapshot().Enabled {
		return errors.New("请先启用节点评估")
	}
	cfg := r.snapshot()
	now := time.Now()
	nodes, err := a.evaluationNodes()
	if err != nil {
		return err
	}
	state, err := loadEvaluationSwitch(a.evaluationPath("switch.json"), now)
	if err != nil || now.Unix() < state.HoldUntil || now.Unix() < state.Started {
		return errors.New("上次切换仍在冷却或恢复窗口")
	}
	stats := evaluateSamples(r.history.samples(now), evaluationPeriod(cfg, now).zone)
	node := chooseEvaluationNode(r.evaluationEligible(nodes, cfg, now), 0, stats, r.evaluationTargetIDs(cfg))
	if node.id == 0 {
		return errors.New("场景尚无样本充足且通过风险筛选的节点")
	}
	return a.commitManagedSelection(evaluationNode{}, node, nil, false, now)
}
