package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const (
	evaluationSlot         = 15 * time.Minute
	evaluationSlotTokens   = 12
	evaluationRetention    = 14 * 24 * time.Hour
	evaluationHistoryLimit = 8192
	evaluationRecordSize   = 48
	evaluationCheckpoint   = "MLEVAL01"
	evaluationMaxFileSize  = len(evaluationCheckpoint) + 4 + evaluationHistoryLimit*evaluationRecordSize
)

type evaluationStage uint8

const (
	evaluationUnknown evaluationStage = iota
	evaluationSucceeded
	evaluationFailed
)

// evaluationSample stores one reserved DoH and HTTPS pair. The zero-value
// stage denotes an unobserved phase, including a connection without a chain.
type evaluationSample struct {
	ID          uint64
	At          int64
	Node        uint64
	Target      uint32
	TTFBMillis  uint32
	TotalMillis uint32
	HTTPStatus  uint16
	DNS         evaluationStage
	TLS         evaluationStage
	HTTP        evaluationStage
	HTTPS       evaluationStage
	Final       uint8
	Period      uint8
	Class       uint8
	Reserved    [3]byte
}

type evaluationHistory struct {
	mu           sync.Mutex
	writeMu      sync.Mutex
	rows         []evaluationSample
	nextID       uint64
	slotStart    time.Time
	tokens       int
	classTokens  [3]int
	idCeiling    uint64
	blockedUntil time.Time
}

// reserve consumes both tokens for a pair while holding the same lock that
// records its unknown result. A canceled or partial pair has no refund path.
func (h *evaluationHistory) reserve(now time.Time, node uint64, target uint32) (uint64, bool) {
	return h.reserveClass(now, node, target, evaluationUnclassified, 0, 0)
}

func (h *evaluationHistory) reserveClass(now time.Time, node uint64, target uint32, class evaluationClass, slotOfDay, period uint8) (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.rows) > 0 && now.Unix() < h.rows[len(h.rows)-1].At {
		return 0, false
	}
	h.expire(now)
	if len(h.rows) >= evaluationHistoryLimit || (h.idCeiling != 0 && h.nextID >= h.idCeiling) || !h.chargeClass(now, 2, class, slotOfDay) {
		return 0, false
	}
	h.nextID++
	h.rows = append(h.rows, evaluationSample{ID: h.nextID, At: now.Unix(), Node: node, Target: target, Class: uint8(class), Period: period})
	return h.nextID, true
}

// reserveRisk charges the same slot budget before each reputation-source
// request. Reputation results are stored separately from timing samples.
func (h *evaluationHistory) reserveRisk(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.charge(now, 1)
}

func (h *evaluationHistory) charge(now time.Time, cost int) bool {
	slot := now.Truncate(evaluationSlot)
	if now.Before(h.blockedUntil) || slot.Before(h.slotStart) {
		return false
	}
	if slot.After(h.slotStart) {
		h.slotStart = slot
		h.tokens = evaluationSlotTokens
	}
	if h.tokens < cost {
		return false
	}
	h.tokens -= cost
	return true
}

type evaluationClass uint8

const (
	evaluationExplore evaluationClass = iota
	evaluationQualify
	evaluationReserve
	evaluationUnclassified
)

// Within each four-hour period, these quotas sum to 36 exploration,
// 108 qualification and 48 risk/confirmation tokens, with no borrowing.
func evaluationQuotas(slot uint8) [3]int {
	slot %= 16
	explore := 2
	if slot == 0 || slot == 8 {
		explore = 4
	}
	reserve := 2
	if slot%2 == 1 {
		reserve = 4
	}
	return [3]int{explore, evaluationSlotTokens - explore - reserve, reserve}
}

func (h *evaluationHistory) chargeClass(now time.Time, cost int, class evaluationClass, slotOfDay uint8) bool {
	if class > evaluationReserve {
		return h.charge(now, cost)
	}
	slot := now.Truncate(evaluationSlot)
	if slot.After(h.slotStart) {
		h.classTokens = evaluationQuotas(slotOfDay)
	}
	if h.classTokens[class] < cost || !h.charge(now, cost) {
		return false
	}
	h.classTokens[class] -= cost
	return true
}

func (h *evaluationHistory) reserveRiskClass(now time.Time, slotOfDay uint8) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.chargeClass(now, 1, evaluationReserve, slotOfDay)
}

const evaluationIDBlock = uint64(1 << 32)

// The ceiling is committed before any ID from the new block can escape.
// Unused IDs from a previous process are deliberately skipped.
func (h *evaluationHistory) allocateIDBlock(path string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	lock, err := acquireKernelFileLock(path + ".lock")
	if err != nil {
		return err
	}
	defer lock.release()
	var ceiling uint64
	if err := readJSON(path, &ceiling); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if ceiling < h.nextID || ceiling > ^uint64(0)-evaluationIDBlock {
		return errors.New("evaluation ID checkpoint missing, inconsistent or exhausted")
	}
	if err := writeJSONAtomic(path, ceiling+evaluationIDBlock); err != nil {
		return err
	}
	h.nextID, h.idCeiling = ceiling, ceiling+evaluationIDBlock
	return nil
}

func (h *evaluationHistory) expire(now time.Time) {
	cutoff := now.Add(-evaluationRetention).Unix()
	first := 0
	for first < len(h.rows) && h.rows[first].At <= cutoff {
		first++
	}
	if first > 0 {
		copy(h.rows, h.rows[first:])
		h.rows = h.rows[:len(h.rows)-first]
	}
}

type evaluationResult struct {
	DNS, TLS, HTTP, HTTPS   evaluationStage
	TTFBMillis, TotalMillis uint32
	HTTPStatus              uint16
}

// finish records the phases that were actually observed. The caller must
// discard observations without the required connection attribution.
func (h *evaluationHistory) finish(id uint64, outcome evaluationResult) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.rows) - 1; i >= 0; i-- {
		row := &h.rows[i]
		if row.ID != id {
			continue
		}
		if row.Final != 0 {
			return false
		}
		row.DNS, row.TLS, row.HTTP, row.HTTPS = outcome.DNS, outcome.TLS, outcome.HTTP, outcome.HTTPS
		row.TTFBMillis, row.TotalMillis, row.HTTPStatus = outcome.TTFBMillis, outcome.TotalMillis, outcome.HTTPStatus
		row.Final = 1
		return true
	}
	return false
}

func (h *evaluationHistory) samples(now time.Time) []evaluationSample {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.expire(now)
	return append([]evaluationSample(nil), h.rows...)
}

func (h *evaluationHistory) checkpoint(path string, now time.Time) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	rows := h.samples(now)
	var b bytes.Buffer
	b.Grow(len(evaluationCheckpoint) + 4 + len(rows)*evaluationRecordSize)
	b.WriteString(evaluationCheckpoint)
	if err := binary.Write(&b, binary.LittleEndian, uint32(len(rows))); err != nil {
		return err
	}
	if err := binary.Write(&b, binary.LittleEndian, rows); err != nil {
		return err
	}
	return writeFileAtomic(path, b.Bytes(), 0o600)
}

// reopenEvaluationHistory blocks the rest of the current slot. A crash may
// have consumed uncheckpointed tokens, so restarting cannot respend them.
func reopenEvaluationHistory(path string, now time.Time) (*evaluationHistory, error) {
	h := &evaluationHistory{blockedUntil: now.Truncate(evaluationSlot).Add(evaluationSlot)}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(evaluationMaxFileSize)+1))
	if err != nil {
		return nil, err
	}
	if len(data) < len(evaluationCheckpoint)+4 || len(data) > evaluationMaxFileSize ||
		!bytes.HasPrefix(data, []byte(evaluationCheckpoint)) {
		return nil, errors.New("invalid evaluation checkpoint header or size")
	}
	count := binary.LittleEndian.Uint32(data[len(evaluationCheckpoint):])
	data = data[len(evaluationCheckpoint)+4:]
	if count > evaluationHistoryLimit || len(data) != int(count)*evaluationRecordSize {
		return nil, errors.New("invalid evaluation checkpoint record count")
	}
	h.rows = make([]evaluationSample, count, evaluationHistoryLimit)
	if err := binary.Read(bytes.NewReader(data), binary.LittleEndian, h.rows); err != nil {
		return nil, fmt.Errorf("decode evaluation checkpoint: %w", err)
	}
	var latest int64
	for _, row := range h.rows {
		if row.ID <= h.nextID || row.At < latest {
			return nil, errors.New("unordered evaluation checkpoint")
		}
		h.nextID = row.ID
		latest = row.At
	}
	if len(h.rows) > 0 {
		lastSlot := time.Unix(latest, 0).Truncate(evaluationSlot).Add(evaluationSlot)
		if lastSlot.After(h.blockedUntil) {
			h.blockedUntil = lastSlot
		}
	}
	h.expire(now)
	return h, nil
}
