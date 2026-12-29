package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"time"
)

const evaluationThroughputSize = 1 << 20

type evaluationThroughputState struct {
	Day   string `json:"day"`
	Bytes int64  `json:"bytes"`
	Last  int64  `json:"last"`
}

func reserveEvaluationThroughput(path string, now time.Time) error {
	var state evaluationThroughputState
	if err := readJSON(path, &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if state.Last != 0 && now.Sub(time.Unix(state.Last, 0)) < time.Hour {
		return errors.New("每小时最多执行一次吞吐测试")
	}
	day := now.UTC().Format("2006-01-02")
	if day != state.Day {
		state.Day, state.Bytes = day, 0
	}
	if state.Bytes >= 4*evaluationThroughputSize {
		return errors.New("已达到当日吞吐测试额度")
	}
	state.Bytes += evaluationThroughputSize
	state.Last = now.Unix()
	return writeJSONAtomic(path, state)
}

func (a *App) handleEvaluationThroughput(w http.ResponseWriter, req *http.Request) {
	r := a.evaluation
	if r == nil || !r.snapshot().Enabled || !r.resourcesReady() {
		writeErr(w, http.StatusConflict, "节点评估未启用或资源不足")
		return
	}
	var input struct{ Node string }
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 2048)).Decode(&input) != nil || input.Node == "" {
		writeErr(w, http.StatusBadRequest, "请选择测速节点")
		return
	}
	if !r.throughput.TryLock() {
		writeErr(w, http.StatusConflict, "已有吞吐测试正在运行")
		return
	}
	defer r.throughput.Unlock()
	nodes, err := a.evaluationNodes()
	if err != nil || findEvaluationNode(nodes, input.Node).id == 0 {
		writeErr(w, http.StatusBadRequest, "未找到可测试的节点")
		return
	}
	target, _ := url.Parse("https://speed.cloudflare.com/__down?bytes=1048576")
	var result evaluationProbeResponse
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	leased := a.evaluationLease(ctx, input.Node, func(ticket engineTicket, port int) {
		if err = reserveEvaluationThroughput(a.evaluationPath("throughput.json"), time.Now()); err != nil {
			return
		}
		result, err = a.evaluationProbe(ctx, ticket, port, input.Node, target, target.Hostname(), -evaluationThroughputSize)
	})
	if !leased {
		writeErr(w, http.StatusConflict, "节点探测通道暂不可用")
		return
	}
	if err != nil || result.status != http.StatusOK || result.bytes == 0 {
		writeErr(w, http.StatusBadGateway, "吞吐测试未完成或额度不足")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "bytes": result.bytes, "elapsedMs": result.total,
	})
}
