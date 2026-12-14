package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const atomicLockName = ".atomic-recovery.lock"

var (
	atomicSessionID    = randomToken(16)
	atomicProcessStart = time.Now().UnixNano()
)

type atomicClaim struct {
	Version    int    `json:"version"`
	ClaimID    string `json:"claimId"`
	SessionID  string `json:"sessionId"`
	BootID     string `json:"bootId"`
	PID        int    `json:"pid"`
	PIDStart   string `json:"pidStart"`
	AcquiredAt int64  `json:"acquiredAt"`
	ReleasedAt int64  `json:"releasedAt,omitempty"`
}

type atomicRecoveryLock struct {
	file  *os.File
	path  string
	claim atomicClaim
}

func processBootEvidence() string {
	if value := strings.TrimSpace(os.Getenv("MLCLASH_BOOT_ID")); value != "" {
		return value
	}
	if body, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		if value := strings.TrimSpace(string(body)); value != "" {
			return value
		}
	}
	return "session-" + atomicSessionID
}

func processStartEvidence(pid int) string {
	body, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err == nil {
		text := string(body)
		if end := strings.LastIndexByte(text, ')'); end >= 0 {
			fields := strings.Fields(text[end+1:])
			// After comm, fields start at proc field 3. starttime is field 22.
			if len(fields) > 19 {
				return fields[19]
			}
		}
	}
	return strconv.FormatInt(atomicProcessStart, 10)
}

func currentAtomicClaim() atomicClaim {
	bootID := processBootEvidence()
	pid := os.Getpid()
	pidStart := processStartEvidence(pid)
	sum := sha256.Sum256([]byte(atomicSessionID + "|" + bootID + "|" + strconv.Itoa(pid) + "|" + pidStart))
	return atomicClaim{
		Version: 1, ClaimID: hex.EncodeToString(sum[:]),
		SessionID: atomicSessionID, BootID: bootID, PID: pid, PIDStart: pidStart,
		AcquiredAt: time.Now().Unix(),
	}
}

func writeAtomicClaimLocked(file *os.File, claim atomicClaim) error {
	body, err := json.MarshalIndent(claim, "", "  ")
	if err != nil {
		return err
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	if _, err := file.Seek(0, 0); err != nil {
		return err
	}
	if _, err := file.Write(body); err != nil {
		return err
	}
	return file.Sync()
}

func acquireAtomicRecoveryLock(root string) (*atomicRecoveryLock, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(root, atomicLockName)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, err
	}
	claim := currentAtomicClaim()
	if err := writeAtomicClaimLocked(file, claim); err != nil {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
		return nil, err
	}
	return &atomicRecoveryLock{file: file, path: path, claim: claim}, nil
}

func readAtomicClaim(root string) (atomicClaim, error) {
	var claim atomicClaim
	body, err := os.ReadFile(filepath.Join(root, atomicLockName))
	if err != nil {
		return claim, err
	}
	if err := json.Unmarshal(body, &claim); err != nil {
		return claim, err
	}
	if claim.Version != 1 || claim.ClaimID == "" || claim.SessionID == "" ||
		claim.BootID == "" || claim.PID <= 0 || claim.PIDStart == "" {
		return claim, errors.New("原子恢复 claim 内容不完整")
	}
	return claim, nil
}

func (lock *atomicRecoveryLock) Release() error {
	if lock == nil || lock.file == nil {
		return nil
	}
	released := lock.claim
	released.ReleasedAt = time.Now().Unix()
	claimErr := writeAtomicClaimLocked(lock.file, released)
	unlockErr := syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	closeErr := lock.file.Close()
	lock.file = nil
	return errors.Join(claimErr, unlockErr, closeErr)
}

func withAtomicRecoveryLock(root string, fn func() error) (err error) {
	lock, err := acquireAtomicRecoveryLock(root)
	if err != nil {
		return fmt.Errorf("获取原子恢复锁失败：%w", err)
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	return fn()
}
