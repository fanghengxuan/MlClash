package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const groupEvaluation = "📊 场景自动选择"

type evaluationTarget struct {
	URL    string `json:"url"`
	Status uint16 `json:"status"`
}

type evaluationConfig struct {
	Enabled   bool               `json:"enabled"`
	PeakHour  int                `json:"peakHour"`
	UTCOffset int                `json:"utcOffsetMinutes"`
	Region    string             `json:"region,omitempty"`
	Targets   []evaluationTarget `json:"targets"`
	Revision  uint64             `json:"-"`
}

type evaluationRuntime struct {
	mu         sync.Mutex
	config     evaluationConfig
	history    *evaluationHistory
	streak     evaluationStreak
	secret     []byte
	risk       map[uint64]evaluationRisk
	throughput sync.Mutex
	resourceMu sync.Mutex
	// The runtime scheduler is the only writer of its resource observations.
	resource evaluationResourceState
}

func (a *App) evaluationPath(name string) string {
	return filepath.Join(a.dataDir, "evaluation-"+name)
}

func validateEvaluationConfig(cfg evaluationConfig) error {
	if cfg.PeakHour < 0 || cfg.PeakHour > 23 || cfg.UTCOffset < -12*60 || cfg.UTCOffset > 14*60 || cfg.UTCOffset%15 != 0 {
		return errors.New("晚高峰和 UTC 时差无效")
	}
	if cfg.Region != "" && (len(cfg.Region) != 2 || strings.Trim(cfg.Region, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "") {
		return errors.New("地区须为两个大写字母")
	}
	if len(cfg.Targets) > 2 || (cfg.Enabled && len(cfg.Targets) == 0) {
		return errors.New("启用场景须配置一至两个必达目标")
	}
	for i, target := range cfg.Targets {
		u, err := url.Parse(target.URL)
		if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			!strings.Contains(u.Hostname(), ".") || net.ParseIP(u.Hostname()) != nil || strings.Contains(u.Hostname(), "%") ||
			(u.Port() != "" && u.Port() != "443") || len(target.URL) > 512 || target.Status < 200 || target.Status >= 400 {
			return errors.New("目标须为不含认证、查询串或片段的公网 HTTPS 域名，并指定预期状态")
		}
		if i > 0 && strings.EqualFold(u.Hostname(), evaluationTargetHost(cfg.Targets[0])) {
			return errors.New("必达目标须使用不同主机")
		}
	}
	return nil
}

func evaluationTargetHost(target evaluationTarget) string {
	u, _ := url.Parse(target.URL)
	return u.Hostname()
}

func (r *evaluationRuntime) digest(parts ...[]byte) uint64 {
	hash := hmac.New(sha256.New, r.secret)
	for _, part := range parts {
		_ = binary.Write(hash, binary.LittleEndian, uint64(len(part)))
		_, _ = hash.Write(part)
	}
	return binary.LittleEndian.Uint64(hash.Sum(nil))
}

func (r *evaluationRuntime) targetID(cfg evaluationConfig, target evaluationTarget) uint32 {
	return uint32(r.digest([]byte(fmt.Sprintf("dns-v1:%d:%d:%s:%s:%d",
		cfg.PeakHour, cfg.UTCOffset, cfg.Region, target.URL, target.Status))))
}

func (a *App) initEvaluation(now time.Time) error {
	r := &evaluationRuntime{risk: make(map[uint64]evaluationRisk)}
	r.config = evaluationConfig{PeakHour: 19, UTCOffset: 8 * 60, Targets: []evaluationTarget{
		{URL: "https://github.com/robots.txt", Status: 200},
		{URL: "https://www.google.com/generate_204", Status: 204},
	}}
	if err := readJSON(a.evaluationPath("config.json"), &r.config); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := validateEvaluationConfig(r.config); err != nil {
		return err
	}
	key, err := os.ReadFile(a.evaluationPath("identity"))
	if errors.Is(err, os.ErrNotExist) {
		key = []byte(randomToken(32))
		err = writeFileAtomic(a.evaluationPath("identity"), key, 0o600)
	}
	if err != nil || len(key) != 64 {
		return errors.New("无法加载节点评估身份密钥")
	}
	r.secret = key
	if err := readJSON(a.evaluationPath("risk.json"), &r.risk); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(r.risk) > 63 {
		return errors.New("风险记录超过容量")
	}
	if r.risk == nil {
		r.risk = make(map[uint64]evaluationRisk)
	}
	history, err := reopenEvaluationHistory(a.evaluationPath("history"), now)
	if err != nil {
		return err
	}
	r.history = history
	if _, err := loadEvaluationSwitch(a.evaluationPath("switch.json"), now); err != nil {
		return err
	}
	a.evaluation = r
	return nil
}

func (r *evaluationRuntime) snapshot() evaluationConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.config
}

func (a *App) handleEvaluation(w http.ResponseWriter, req *http.Request) {
	r := a.evaluation
	if r == nil {
		writeErr(w, http.StatusServiceUnavailable, "节点评估未就绪")
		return
	}
	if req.Method == http.MethodGet {
		cfg := r.snapshot()
		now := time.Now()
		rows := r.history.samples(now)
		reply := map[string]any{"ok": true, "config": cfg, "samples": len(rows), "samplingReady": r.resourcesReady()}
		if req.URL.Query().Get("details") == "1" && cfg.Enabled {
			if nodes, err := a.evaluationNodes(); err == nil {
				reply["nodes"] = r.evaluationSummaries(cfg, now, nodes, rows)
			}
		}
		writeJSON(w, http.StatusOK, reply)
		return
	}
	var cfg evaluationConfig
	decoder := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil {
		writeErr(w, http.StatusBadRequest, "场景配置无效")
		return
	}
	if err := validateEvaluationConfig(cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a.evaluationSelection.Lock()
	defer a.evaluationSelection.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := writeJSONAtomic(a.evaluationPath("config.json"), cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存场景配置失败")
		return
	}
	cfg.Revision = r.config.Revision + 1
	r.config = cfg
	r.streak = evaluationStreak{}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
}
