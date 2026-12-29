package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestEvaluationPeakBudgetCategories(t *testing.T) {
	var total [3]int
	for i := uint8(0); i < 16; i++ {
		for category, count := range evaluationQuotas(i) {
			total[category] += count * 14
		}
	}
	if total != [3]int{504, 1512, 672} {
		t.Fatalf("unexpected peak allocations: %v", total)
	}
	history := &evaluationHistory{}
	now := time.Unix(1800000000, 0)
	for i := 0; i < 2; i++ {
		if !history.reserveRiskClass(now, 0) {
			t.Fatal("reserve unavailable")
		}
	}
	if history.reserveRiskClass(now, 0) {
		t.Fatal("risk borrowed qualification tokens")
	}
	if _, ok := history.reserveClass(now, 1, 1, evaluationQualify, 0, 1); !ok {
		t.Fatal("risk exhausted a different category")
	}
}

func TestEvaluationIDsSurvivePowerLossBeforeFirstCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sequence")
	now := time.Unix(1800000000, 0).Truncate(evaluationSlot)
	first := &evaluationHistory{}
	if err := first.allocateIDBlock(path); err != nil {
		t.Fatal(err)
	}
	before, ok := first.reserve(now, 1, 1)
	if !ok {
		t.Fatal("initial sample not admitted")
	}
	after, err := reopenEvaluationHistory(filepath.Join(dir, "never-written"), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := after.allocateIDBlock(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := after.reserve(now, 1, 1); ok {
		t.Fatal("reboot reused interrupted slot")
	}
	id, ok := after.reserve(now.Add(evaluationSlot), 1, 1)
	if !ok || id <= before || id <= evaluationIDBlock {
		t.Fatalf("reboot reused an evidence ID: before=%d after=%d", before, id)
	}
}

func TestEvaluationFastestTargetCannotMaskRegression(t *testing.T) {
	targets := []uint32{1, 2}
	makeScore := func(first, second uint32) evaluationScore {
		bucket := func(ms uint32) *evaluationBucket {
			return &evaluationBucket{https: evaluationRate{20, 20}, ttfb: []uint32{ms}}
		}
		return evaluationScore{
			minimum: evaluationRate{20, 20}, worst: max(first, second),
			buckets: map[uint32][2]*evaluationBucket{
				1: {bucket(first), bucket(first)}, 2: {bucket(second), bucket(second)},
			},
		}
	}
	if evaluationBetter(makeScore(260, 350), makeScore(100, 500), targets) {
		t.Fatal("the overall improvement hid a target regression")
	}
	if !evaluationBetter(makeScore(100, 350), makeScore(100, 500), targets) {
		t.Fatal("a consistent candidate did not qualify")
	}
	bucket := &evaluationBucket{complete: 19, seen: 19, ttfb: make([]uint32, 19)}
	if bucket.qualified() {
		t.Fatal("19 samples qualified")
	}
}

func TestEvaluationFaultEvidenceCannotBeReplayed(t *testing.T) {
	var decision evaluationStreak
	now := time.Unix(1800000000, 0).Truncate(evaluationRound)
	if decision.add(1, 2, 10, true, now, []uint64{1, 2, 3}) ||
		decision.add(1, 2, 10, true, now.Add(evaluationRound), []uint64{1, 4, 5}) {
		t.Fatal("old failure counted as independently observed")
	}
	for i := 0; i < 3; i++ {
		id := uint64(6 + 3*i)
		got := decision.add(1, 2, 10, true, now.Add(time.Duration(i+2)*evaluationRound), []uint64{id, id + 1, id + 2})
		if got != (i == 2) {
			t.Fatalf("unexpected decision at independent cycle %d: %t", i, got)
		}
	}
}

func TestEvaluationSwitchPersistsIntentBeforeControllerAndFreezesAfterInterruptedWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switch.json")
	now := time.Unix(1800000000, 0)
	cut := errors.New("interrupted after selector write")
	err := commitEvaluationSwitch(path, 1, 2, []uint64{91, 92}, false, now, func() error {
		var intent evaluationSwitchState
		if err := readJSON(path, &intent); err != nil || intent.Confirmed || intent.To != 2 || len(intent.Evidence) != 2 {
			t.Fatalf("controller reached without durable intent: %+v %v", intent, err)
		}
		return cut
	})
	if !errors.Is(err, cut) {
		t.Fatalf("unexpected switch error: %v", err)
	}
	reboot := now.Add(10 * time.Minute)
	state, err := loadEvaluationSwitch(path, reboot)
	if err != nil || !state.Recovered || state.Confirmed || state.HoldUntil != reboot.Add(evaluationCooldown).Unix() {
		t.Fatalf("recovery did not conservatively preserve cooldown: %+v %v", state, err)
	}
}
