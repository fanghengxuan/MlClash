package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func appendLockEvidence(path, line string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(f, line)
	return errors.Join(writeErr, f.Close())
}

func TestAtomicRecoveryProcessHelper(t *testing.T) {
	if os.Getenv("MLCLASH_ATOMIC_HELPER") != "1" {
		return
	}
	root := os.Getenv("MLCLASH_ATOMIC_ROOT")
	evidence := os.Getenv("MLCLASH_ATOMIC_EVIDENCE")
	if root == "" || evidence == "" {
		t.Fatal("helper environment is incomplete")
	}
	if err := appendLockEvidence(evidence, "ready "+strconv.Itoa(os.Getpid())); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireAtomicRecoveryLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := appendLockEvidence(evidence, "start "+strconv.Itoa(os.Getpid())); err != nil {
		_ = lock.Release()
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	recoverErr := recoverAtomicTransactionsLocked(root)
	if err := appendLockEvidence(evidence, "end "+strconv.Itoa(os.Getpid())); err != nil {
		recoverErr = errors.Join(recoverErr, err)
	}
	releaseErr := lock.Release()
	if err := errors.Join(recoverErr, releaseErr); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentProcessesSerializeRecoveryAndKeepStableClaim(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "geosite.dat")
	sidecar := filepath.Join(root, ".geosite.stamp")
	if err := os.WriteFile(target, []byte("old-main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("old-stamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureLegacyAtomicManifest(target, []atomicSidecar{{path: sidecar}}); err != nil {
		t.Fatal(err)
	}
	err := publishValidatedFileWithHooks(root, target, []byte("new-main"), 0o644, func() bool { return true },
		func(string) ([]atomicSidecar, error) {
			return []atomicSidecar{{path: sidecar, body: []byte("new-stamp"), perm: 0o600}}, nil
		},
		atomicTransactionHooks{afterPublish: func(index int, _ *atomicTransaction) error {
			if index == 0 {
				return fmt.Errorf("%w", errAtomicTransactionInterrupted)
			}
			return nil
		}})
	if err != nil && !errors.Is(err, errAtomicTransactionInterrupted) {
		t.Fatal(err)
	}

	evidence := filepath.Join(root, "lock-evidence.txt")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	startHelper := func() (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAtomicRecoveryProcessHelper$")
		cmd.Env = append(os.Environ(),
			"MLCLASH_ATOMIC_HELPER=1",
			"MLCLASH_ATOMIC_ROOT="+root,
			"MLCLASH_ATOMIC_EVIDENCE="+evidence,
			"MLCLASH_BOOT_ID=test-boot",
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, &stdout, &stderr
	}
	cmd1, out1, err1 := startHelper()
	cmd2, out2, err2 := startHelper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		body, _ := os.ReadFile(evidence)
		ready := 0
		for _, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(line, "ready ") {
				ready++
			}
		}
		if ready >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("helpers did not reach lock contention: %s", body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("helper 1 failed: %v\nstdout=%s\nstderr=%s", err, out1.String(), err1.String())
	}
	if err := cmd2.Wait(); err != nil {
		t.Fatalf("helper 2 failed: %v\nstdout=%s\nstderr=%s", err, out2.String(), err2.String())
	}

	body, err := os.ReadFile(evidence)
	if err != nil {
		t.Fatal(err)
	}
	var ordered []string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "start ") || strings.HasPrefix(line, "end ") {
			ordered = append(ordered, line)
		}
	}
	if len(ordered) != 4 || !strings.HasPrefix(ordered[0], "start ") ||
		!strings.HasPrefix(ordered[1], "end ") || !strings.HasPrefix(ordered[2], "start ") ||
		!strings.HasPrefix(ordered[3], "end ") ||
		strings.TrimPrefix(ordered[0], "start ") != strings.TrimPrefix(ordered[1], "end ") ||
		strings.TrimPrefix(ordered[2], "start ") != strings.TrimPrefix(ordered[3], "end ") {
		t.Fatalf("recoveries interleaved instead of serializing: %v", ordered)
	}
	if string(mustRead(t, target)) != "new-main" || string(mustRead(t, sidecar)) != "new-stamp" {
		t.Fatal("concurrent recovery did not leave the complete committed generation")
	}
	claim, err := readAtomicClaim(root)
	if err != nil {
		t.Fatal(err)
	}
	lastPID, _ := strconv.Atoi(strings.TrimPrefix(ordered[3], "end "))
	if claim.PID != lastPID || claim.BootID != "test-boot" || claim.SessionID == "" ||
		claim.PIDStart == "" || claim.ClaimID == "" || claim.ReleasedAt == 0 {
		t.Fatalf("claim is not bound to the final recovery owner: %+v", claim)
	}

	generation, present, valid := atomicManifestGeneration(target)
	if !present || !valid || generation == "" {
		t.Fatal("final manifest is not committed")
	}
	if err := recoverAtomicTransactions(root); err != nil {
		t.Fatal(err)
	}
	claim1, err := readAtomicClaim(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := recoverAtomicTransactions(root); err != nil {
		t.Fatal(err)
	}
	claim2, err := readAtomicClaim(root)
	if err != nil {
		t.Fatal(err)
	}
	if claim1.ClaimID != claim2.ClaimID || claim2.PID != os.Getpid() {
		t.Fatalf("repeated recovery is not idempotent: first=%+v second=%+v", claim1, claim2)
	}
	generation2, present2, valid2 := atomicManifestGeneration(target)
	if generation2 != generation || !present2 || !valid2 {
		t.Fatal("repeated recovery changed the committed generation")
	}
}
