package main

import (
	"errors"
	"os"
	"sort"
	"time"
)

const (
	evaluationMinSamples = 20
	evaluationMinDays    = 3
	evaluationCooldown   = 30 * time.Minute
	evaluationPeak       = 1
)

type evaluationRate struct{ success, attempts int }

func (r evaluationRate) qualified() bool {
	return r.attempts >= evaluationMinSamples && r.success*100 >= r.attempts*95
}

func (r evaluationRate) lower(other evaluationRate) bool {
	return int64(r.success)*int64(other.attempts) < int64(other.success)*int64(r.attempts)
}

func (r *evaluationRate) add(stage evaluationStage) {
	if stage == evaluationUnknown {
		return
	}
	r.attempts++
	if stage == evaluationSucceeded {
		r.success++
	}
}

type evaluationBucket struct {
	dns, tls, http, https evaluationRate
	seen, complete        int
	dates                 map[string]bool
	ttfb                  []uint32
}

type evaluationStats struct {
	buckets map[uint64]map[uint32][2]*evaluationBucket
	windows map[uint64]map[uint32]map[time.Time]evaluationSample
}

func evaluateSamples(rows []evaluationSample, zone *time.Location) evaluationStats {
	out := evaluationStats{
		buckets: make(map[uint64]map[uint32][2]*evaluationBucket),
		windows: make(map[uint64]map[uint32]map[time.Time]evaluationSample),
	}
	for _, row := range rows {
		if row.Period > evaluationPeak {
			continue
		}
		if out.buckets[row.Node] == nil {
			out.buckets[row.Node] = make(map[uint32][2]*evaluationBucket)
			out.windows[row.Node] = make(map[uint32]map[time.Time]evaluationSample)
		}
		buckets := out.buckets[row.Node][row.Target]
		bucket := buckets[row.Period]
		if bucket == nil {
			bucket = &evaluationBucket{dates: make(map[string]bool)}
			buckets[row.Period] = bucket
			out.buckets[row.Node][row.Target] = buckets
		}
		bucket.seen++
		bucket.dns.add(row.DNS)
		bucket.tls.add(row.TLS)
		bucket.http.add(row.HTTP)
		bucket.https.add(row.HTTPS)
		at := time.Unix(row.At, 0)
		if row.DNS != evaluationUnknown && row.HTTPS != evaluationUnknown {
			bucket.complete++
			bucket.dates[at.In(zone).Format("2006-01-02")] = true
		}
		if row.HTTPS == evaluationSucceeded {
			bucket.ttfb = append(bucket.ttfb, row.TTFBMillis)
		}
		if out.windows[row.Node][row.Target] == nil {
			out.windows[row.Node][row.Target] = make(map[time.Time]evaluationSample)
		}
		out.windows[row.Node][row.Target][at.Truncate(evaluationSlot)] = row
	}
	for _, targets := range out.buckets {
		for _, buckets := range targets {
			for _, bucket := range buckets {
				if bucket != nil {
					sort.Slice(bucket.ttfb, func(i, j int) bool { return bucket.ttfb[i] < bucket.ttfb[j] })
				}
			}
		}
	}
	return out
}

func evaluationQuantile(values []uint32, percent int) uint32 {
	return values[(len(values)*percent+99)/100-1]
}

func (b *evaluationBucket) qualified() bool {
	return b != nil && b.complete >= evaluationMinSamples && b.complete*100 >= b.seen*95 &&
		len(b.dates) >= evaluationMinDays && len(b.ttfb) >= evaluationMinSamples &&
		b.dns.qualified() && b.tls.qualified() && b.http.qualified() && b.https.qualified()
}

type evaluationScore struct {
	buckets map[uint32][2]*evaluationBucket
	minimum evaluationRate
	worst   uint32
}

func (s evaluationStats) score(node uint64, targets []uint32) (evaluationScore, bool) {
	score := evaluationScore{buckets: s.buckets[node], minimum: evaluationRate{1, 1}}
	for _, target := range targets {
		buckets := score.buckets[target]
		for _, bucket := range buckets {
			if !bucket.qualified() {
				return evaluationScore{}, false
			}
			if bucket.https.lower(score.minimum) {
				score.minimum = bucket.https
			}
		}
		score.worst = max(score.worst, evaluationQuantile(buckets[evaluationPeak].ttfb, 95))
	}
	return score, len(targets) > 0
}

func evaluationBetter(candidate, current evaluationScore, targets []uint32) bool {
	for _, target := range targets {
		for period, sample := range candidate.buckets[target] {
			if sample.https.lower(current.buckets[target][period].https) {
				return false
			}
		}
	}
	cr, ar := candidate.minimum, current.minimum
	if 100*(int64(cr.success)*int64(ar.attempts)-int64(ar.success)*int64(cr.attempts)) >= 2*int64(cr.attempts)*int64(ar.attempts) {
		return true
	}
	if uint64(candidate.worst)+100 > uint64(current.worst) || uint64(candidate.worst)*100 > uint64(current.worst)*85 {
		return false
	}
	for _, target := range targets {
		peak := uint64(evaluationQuantile(candidate.buckets[target][evaluationPeak].ttfb, 95))
		old := uint64(evaluationQuantile(current.buckets[target][evaluationPeak].ttfb, 95))
		if peak > old+100 || peak*100 > old*110 {
			return false
		}
	}
	return true
}

type evaluationSwitchState struct {
	From      uint64   `json:"from"`
	To        uint64   `json:"to"`
	Evidence  []uint64 `json:"evidence"`
	Started   int64    `json:"started"`
	HoldUntil int64    `json:"holdUntil"`
	Confirmed bool     `json:"confirmed"`
	Recovered bool     `json:"recovered,omitempty"`
	Fault     bool     `json:"fault"`
}

func loadEvaluationSwitch(path string, now time.Time) (evaluationSwitchState, error) {
	var state evaluationSwitchState
	if err := readJSON(path, &state); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, nil
		}
		return state, err
	}
	if !state.Confirmed && !state.Recovered {
		// Persist the conservative recovery window before any future action.
		state.HoldUntil = max(state.HoldUntil, now.Add(evaluationCooldown).Unix())
		state.Recovered = true
		if err := writeJSONAtomic(path, state); err != nil {
			return evaluationSwitchState{}, err
		}
	}
	return state, nil
}

// The caller serializes this operation with API writes and supplies a guarded
// selector closure which confirms the route by reading it back.
func commitEvaluationSwitch(path string, from, to uint64, evidence []uint64, fault bool, now time.Time, selectAndConfirm func() error) error {
	state := evaluationSwitchState{
		From: from, To: to, Evidence: evidence, Started: now.Unix(),
		HoldUntil: now.Add(evaluationCooldown).Unix(), Fault: fault,
	}
	if err := writeJSONAtomic(path, state); err != nil {
		return err
	}
	if err := selectAndConfirm(); err != nil {
		return err
	}
	state.Confirmed = true
	state.HoldUntil = max(state.HoldUntil, time.Now().Add(evaluationCooldown).Unix())
	return writeJSONAtomic(path, state)
}

type evaluationStreak struct {
	from, to uint64
	target   uint32
	fault    bool
	slot     time.Time
	evidence []uint64
	count    int
}

func (s *evaluationStreak) add(from, to uint64, target uint32, fault bool, slot time.Time, evidence []uint64) bool {
	if !slot.After(s.slot) {
		return false
	}
	if s.from != from || s.to != to || s.target != target || s.fault != fault || !slot.Equal(s.slot.Add(evaluationRound)) {
		*s = evaluationStreak{from: from, to: to, target: target, fault: fault}
	}
	for _, id := range evidence {
		if id == 0 {
			*s = evaluationStreak{slot: slot}
			return false
		}
		for _, old := range s.evidence {
			if old == id {
				*s = evaluationStreak{slot: slot}
				return false
			}
		}
		s.evidence = append(s.evidence, id)
	}
	s.slot = slot
	s.count++
	return s.count >= 3
}

type evaluationBucketSummary struct {
	DNS       [2]int  `json:"dnsSuccessAttempts"`
	TLS       [2]int  `json:"tlsSuccessAttempts"`
	HTTP      [2]int  `json:"httpSuccessAttempts"`
	EndToEnd  [2]int  `json:"httpsSuccessAttempts"`
	Unknown   int     `json:"unknownPairs"`
	Dates     int     `json:"dates"`
	P50       *uint32 `json:"ttfbP50Ms,omitempty"`
	P95       *uint32 `json:"ttfbP95Ms,omitempty"`
	IQR       *uint32 `json:"ttfbIQRMs,omitempty"`
	Qualified bool    `json:"qualified"`
}

type evaluationNodeSummary struct {
	Name      string                                `json:"name"`
	Risk      string                                `json:"risk,omitempty"`
	Targets   map[string][2]evaluationBucketSummary `json:"targets"`
	Qualified bool                                  `json:"qualified"`
}

func (r *evaluationRuntime) evaluationSummaries(cfg evaluationConfig, now time.Time, nodes []evaluationNode, rows []evaluationSample) []evaluationNodeSummary {
	stats := evaluateSamples(rows, evaluationPeriod(cfg, now).zone)
	ids := r.evaluationTargetIDs(cfg)
	summaries := make([]evaluationNodeSummary, 0, len(nodes))
	for _, node := range nodes {
		_, sufficient := stats.score(node.id, ids)
		summary := evaluationNodeSummary{
			Name: node.name, Risk: r.riskFor(node.id, now).Level,
			Targets: make(map[string][2]evaluationBucketSummary), Qualified: sufficient && r.eligible(node.id, cfg, now),
		}
		for i, target := range cfg.Targets {
			var periods [2]evaluationBucketSummary
			for period, bucket := range stats.buckets[node.id][ids[i]] {
				if bucket == nil {
					continue
				}
				periods[period] = evaluationBucketSummary{
					DNS:      [2]int{bucket.dns.success, bucket.dns.attempts},
					TLS:      [2]int{bucket.tls.success, bucket.tls.attempts},
					HTTP:     [2]int{bucket.http.success, bucket.http.attempts},
					EndToEnd: [2]int{bucket.https.success, bucket.https.attempts},
					Unknown:  bucket.seen - bucket.complete, Dates: len(bucket.dates), Qualified: bucket.qualified(),
				}
				if len(bucket.ttfb) > 0 {
					length := len(bucket.ttfb)
					p50 := uint32((uint64(bucket.ttfb[(length-1)/2]) + uint64(bucket.ttfb[length/2])) / 2)
					p95 := evaluationQuantile(bucket.ttfb, 95)
					iqr := evaluationQuantile(bucket.ttfb, 75) - evaluationQuantile(bucket.ttfb, 25)
					periods[period].P50, periods[period].P95, periods[period].IQR = &p50, &p95, &iqr
				}
			}
			summary.Targets[evaluationTargetHost(target)] = periods
		}
		summaries = append(summaries, summary)
	}
	return summaries
}
