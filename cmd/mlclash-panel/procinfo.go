package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const fdNearLimitRatio = 0.80

// processFDStatus is deliberately observability-only. The panel never changes
// the kernel's soft or hard limit.
type processFDStatus struct {
	State         string   `json:"state"` // observed | unsupported | exited | unknown
	Reason        string   `json:"reason,omitempty"`
	Open          *int     `json:"open,omitempty"`
	SoftLimit     *uint64  `json:"softLimit,omitempty"`
	HardLimit     *uint64  `json:"hardLimit,omitempty"`
	SoftUnlimited bool     `json:"softUnlimited,omitempty"`
	HardUnlimited bool     `json:"hardUnlimited,omitempty"`
	UsageRatio    *float64 `json:"usageRatio,omitempty"`
	NearLimit     *bool    `json:"nearLimit,omitempty"`
}

func (a *App) readMihomoFDStatus(pid int) processFDStatus {
	if a.procRoot != "" {
		return readProcFDStatus(a.procRoot, pid)
	}
	if runtime.GOOS != "linux" {
		return processFDStatus{State: "unsupported", Reason: "当前平台不支持 Linux /proc 文件描述符统计"}
	}
	return readProcFDStatus("/proc", pid)
}

func readProcFDStatus(procRoot string, pid int) processFDStatus {
	if pid <= 0 {
		return processFDStatus{State: "unknown", Reason: "内核进程 PID 尚不可用"}
	}
	pidDir := filepath.Join(procRoot, strconv.Itoa(pid))
	limitsBody, err := os.ReadFile(filepath.Join(pidDir, "limits"))
	if err != nil {
		if os.IsNotExist(err) {
			return processFDStatus{State: "exited", Reason: "内核进程已退出，无法读取文件描述符上限"}
		}
		return processFDStatus{State: "unknown", Reason: "无法读取内核 RLIMIT：" + err.Error()}
	}
	soft, hard, softUnlimited, hardUnlimited, err := parseOpenFileLimits(limitsBody)
	if err != nil {
		return processFDStatus{State: "unknown", Reason: err.Error()}
	}
	entries, err := os.ReadDir(filepath.Join(pidDir, "fd"))
	if err != nil {
		if os.IsNotExist(err) {
			return processFDStatus{State: "exited", Reason: "内核进程已退出，无法读取文件描述符数量"}
		}
		return processFDStatus{State: "unknown", Reason: "无法读取内核文件描述符目录：" + err.Error()}
	}
	open := len(entries)
	status := processFDStatus{
		State:         "observed",
		Open:          &open,
		SoftUnlimited: softUnlimited,
		HardUnlimited: hardUnlimited,
	}
	if !softUnlimited {
		status.SoftLimit = &soft
	}
	if !hardUnlimited {
		status.HardLimit = &hard
	}
	near := false
	if softUnlimited {
		// An unlimited soft limit has no meaningful percentage or near-limit state.
		status.NearLimit = &near
	} else if soft > 0 {
		ratio := float64(open) / float64(soft)
		near = ratio >= fdNearLimitRatio
		status.UsageRatio = &ratio
		status.NearLimit = &near
	} else {
		near = open > 0
		status.NearLimit = &near
	}
	return status
}

func parseOpenFileLimits(body []byte) (uint64, uint64, bool, bool, error) {
	for _, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "Max open files") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Max open files"))
		if len(fields) < 3 || fields[len(fields)-1] != "files" {
			return 0, 0, false, false, fmt.Errorf("无法解析 /proc 的 Max open files 行")
		}
		soft, softUnlimited, err := parseRLimit(fields[len(fields)-3])
		if err != nil {
			return 0, 0, false, false, err
		}
		hard, hardUnlimited, err := parseRLimit(fields[len(fields)-2])
		if err != nil {
			return 0, 0, false, false, err
		}
		return soft, hard, softUnlimited, hardUnlimited, nil
	}
	return 0, 0, false, false, fmt.Errorf("/proc limits 中没有 Max open files")
}

func parseRLimit(raw string) (uint64, bool, error) {
	if raw == "unlimited" {
		return 0, true, nil
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("无法解析 RLIMIT %q", raw)
	}
	return n, false, nil
}
