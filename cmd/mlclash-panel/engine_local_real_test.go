package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestEngineRealCoreLoopbackControl(t *testing.T) {
	if testing.Short() || os.Getenv("MLCLASH_MIHOMO") == "" {
		t.Skip("需要显式提供可在回环隔离运行的真实内核")
	}
	t.Setenv("MLCLASH_NO_IPTABLES", "1")
	a := newTestApp(t)
	a.settings.AllowLan = false
	t.Cleanup(func() { _ = a.engine.Stop() })

	start := httptest.NewRecorder()
	a.handleEngineStart(start, httptest.NewRequest(http.MethodPost, "/api/engine/start", nil))
	if start.Code != http.StatusOK || !engineWanted(a.dataDir) {
		t.Fatalf("最小配置应允许正常启动：%d %s", start.Code, start.Body)
	}
	status := httptest.NewRecorder()
	a.handleStatus(status, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if version, err := a.clash.Version(); err != nil || version == "" ||
		status.Code != http.StatusOK || !strings.Contains(status.Body.String(), version) {
		t.Fatalf("面板常驻客户端和状态接口应读取本地工作核版本：%q %v", version, err)
	}
	stop := httptest.NewRecorder()
	a.handleEngineStop(stop, httptest.NewRequest(http.MethodPost, "/api/engine/stop", nil))
	if stop.Code != http.StatusOK || a.engine.Running() || engineWanted(a.dataDir) {
		t.Fatalf("真实工作核应正常退出并删除标记：%d %s", stop.Code, stop.Body)
	}
}
