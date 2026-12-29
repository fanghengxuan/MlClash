package main

import (
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEvaluationChargesPairsAtomicallyAndSharesRiskBudget(t *testing.T) {
	history := &evaluationHistory{}
	now := time.Unix(1800000000, 0)
	if !history.reserveRisk(now) {
		t.Fatal("risk request should consume one token")
	}
	var workers sync.WaitGroup
	accepted := make(chan uint64, 12)
	for i := 0; i < cap(accepted); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if id, ok := history.reserve(now, 1, 1); ok {
				accepted <- id
			}
		}()
	}
	workers.Wait()
	close(accepted)
	if len(accepted) != 5 {
		t.Fatalf("accepted %d pairs, wanted 5", len(accepted))
	}
	for id := range accepted {
		// A canceled HTTPS half retains the already attributed DNS result.
		if !history.finish(id, evaluationResult{DNS: evaluationSucceeded}) || history.finish(id, evaluationResult{}) {
			t.Fatal("pair completion was not single-use")
		}
	}
	if _, ok := history.reserve(now, 1, 1); ok {
		t.Fatal("canceled halves returned paired tokens")
	}
	if !history.reserveRisk(now) || history.reserveRisk(now) {
		t.Fatal("the remaining single token was not consumed exactly once")
	}
}

func TestEvaluationHistoryRetainsFullWindowAcrossInterruptedSlot(t *testing.T) {
	if got := binary.Size(evaluationSample{}); got != evaluationRecordSize {
		t.Fatalf("sample size = %d, want %d", got, evaluationRecordSize)
	}
	start := time.Unix(1800000000, 0).Truncate(evaluationSlot)
	path := filepath.Join(t.TempDir(), "evaluation.bin")
	history := &evaluationHistory{}
	for slot := 0; slot < int(evaluationRetention/evaluationSlot); slot++ {
		now := start.Add(time.Duration(slot) * evaluationSlot)
		for pair := 0; pair < evaluationSlotTokens/2; pair++ {
			if _, ok := history.reserve(now, uint64(pair+1), 1); !ok {
				t.Fatalf("record lost when history was full at slot %d", slot)
			}
		}
	}
	lastSlot := start.Add(evaluationRetention - evaluationSlot)
	if err := history.checkpoint(path, lastSlot); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if peak := 3*checkpoint.Size() + 3*(128<<10) + (256 << 10); peak >= 2<<20 {
		t.Fatalf("checkpoint and metadata peak %d exceeds disk budget", peak)
	}
	restored, err := reopenEvaluationHistory(path, lastSlot.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	rows := restored.samples(lastSlot.Add(time.Second))
	if len(rows) != 8064 || rows[0].At != start.Unix() || rows[len(rows)-1].Final != 0 {
		t.Fatalf("full window or interrupted pair lost: %d rows", len(rows))
	}
	if restored.reserveRisk(lastSlot.Add(time.Minute)) {
		t.Fatal("restart returned tokens in the interrupted slot")
	}
	nextSlot := start.Add(evaluationRetention)
	if _, ok := restored.reserve(nextSlot, 1, 1); !ok {
		t.Fatal("new slot did not resume")
	}
	if got := len(restored.samples(nextSlot)); got != 8059 {
		t.Fatalf("expired rows not pruned at the rolling boundary: %d", got)
	}
}

func TestEvaluationCheckpointRejectsInvalidARMRecordCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evaluation.bin")
	data := binary.LittleEndian.AppendUint32([]byte(evaluationCheckpoint), 0xf0000000)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopenEvaluationHistory(path, time.Unix(1800000000, 0)); err == nil {
		t.Fatal("corrupt checkpoint count should be rejected")
	}
}

func TestPanelCannotSelectInternalQualityGroup(t *testing.T) {
	a := newBackendTestApp(t)
	req := httptest.NewRequest(http.MethodPut, "/api/select", strings.NewReader(`{"group":"🧪 质量检测","node":"node"}`))
	rec := httptest.NewRecorder()
	a.handleSelect(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("internal selector write status = %d", rec.Code)
	}
}
