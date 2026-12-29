package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func writeProcFixture(t *testing.T, procRoot string, pid, open int, soft, hard string) {
	t.Helper()
	pidDir := filepath.Join(procRoot, strconv.Itoa(pid))
	fdDir := filepath.Join(pidDir, "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < open; i++ {
		if err := os.WriteFile(filepath.Join(fdDir, strconv.Itoa(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	limits := "Limit                     Soft Limit           Hard Limit           Units\n" +
		"Max open files            " + soft + "               " + hard + "               files\n"
	if err := os.WriteFile(filepath.Join(pidDir, "limits"), []byte(limits), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadProcFDStatusParsesCountLimitsAndNearLimit(t *testing.T) {
	root := t.TempDir()
	writeProcFixture(t, root, 4242, 9, "10", "20")
	status := readProcFDStatus(root, 4242)
	if status.State != "observed" || status.Open == nil || *status.Open != 9 ||
		status.SoftLimit == nil || *status.SoftLimit != 10 ||
		status.HardLimit == nil || *status.HardLimit != 20 ||
		status.UsageRatio == nil || *status.UsageRatio != 0.9 ||
		status.NearLimit == nil || !*status.NearLimit {
		t.Fatalf("unexpected /proc status: %+v", status)
	}

	writeProcFixture(t, root, 4243, 2, "100", "unlimited")
	status = readProcFDStatus(root, 4243)
	if status.State != "observed" || status.HardUnlimited != true || status.HardLimit != nil ||
		status.NearLimit == nil || *status.NearLimit {
		t.Fatalf("unexpected unlimited hard-limit status: %+v", status)
	}
}

func TestReadProcFDStatusReportsMalformedAndExited(t *testing.T) {
	root := t.TempDir()
	pidDir := filepath.Join(root, "55")
	if err := os.MkdirAll(filepath.Join(pidDir, "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "limits"), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status := readProcFDStatus(root, 55); status.State != "unknown" || status.Open != nil || status.Reason == "" {
		t.Fatalf("malformed limits should be explicit unknown: %+v", status)
	}
	if status := readProcFDStatus(root, 56); status.State != "exited" || status.Open != nil || status.Reason == "" {
		t.Fatalf("missing process should be explicit exited: %+v", status)
	}
	if status := readProcFDStatus(root, 0); status.State != "unknown" || status.Open != nil {
		t.Fatalf("missing PID should be explicit unknown: %+v", status)
	}
}

func TestStatusReportsRunningMihomoFDWithoutChangingLimits(t *testing.T) {
	a := newBackendTestApp(t)
	a.procRoot = t.TempDir()
	const pid = 7788
	writeProcFixture(t, a.procRoot, pid, 8, "10", "20")
	a.engine.mu.Lock()
	a.engine.running = true
	a.engine.core = &workingCore{
		cmd: &exec.Cmd{Process: &os.Process{Pid: pid}}, done: make(chan struct{}), ready: true,
	}
	a.engine.mu.Unlock()
	a.coreMu.Lock()
	a.coreVersionAt = time.Now()
	a.coreCfgAt = time.Now()
	a.memPID, a.memAt = pid, time.Now()
	a.coreMu.Unlock()

	rec := httptest.NewRecorder()
	a.handleStatus(rec, httptest.NewRequest("GET", "/api/status", nil))
	if rec.Code != 200 {
		t.Fatalf("status returned %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		OK     bool `json:"ok"`
		Engine struct {
			FD processFDStatus `json:"fd"`
		} `json:"engine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	fd := body.Engine.FD
	if !body.OK || fd.State != "observed" || fd.Open == nil || *fd.Open != 8 ||
		fd.SoftLimit == nil || *fd.SoftLimit != 10 || fd.NearLimit == nil || !*fd.NearLimit {
		t.Fatalf("status did not expose FD/RLIMIT additively: %+v", body)
	}
	// No production code writes the soft or hard limit; the fixture must remain intact.
	limits, err := os.ReadFile(filepath.Join(a.procRoot, strconv.Itoa(pid), "limits"))
	if err != nil || string(limits) == "" {
		t.Fatalf("limits fixture changed or disappeared: %v", err)
	}
}

func TestStatusRequiresSessionForDiagnostics(t *testing.T) {
	a := newBackendTestApp(t)
	a.settings.PanelPassword = "enabled"
	a.session = "active-session"

	for _, token := range []string{"", "stale-session", a.session} {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "mmp_token", Value: token})
		}
		rec := httptest.NewRecorder()
		a.handleStatus(rec, req)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var panel map[string]json.RawMessage
		if err := json.Unmarshal(body["panel"], &panel); err != nil {
			t.Fatal(err)
		}
		_, hasDataDir := panel["dataDir"]
		_, hasNetwork := body["net"]
		if authorized := token == a.session; hasDataDir != authorized || hasNetwork != authorized {
			t.Fatalf("unexpected diagnostics visibility for %q: %s", token, rec.Body.String())
		}
	}
}
