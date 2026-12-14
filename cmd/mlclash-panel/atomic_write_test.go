package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAtomicStagesUseUniqueSiblingNames(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "subs.json")
	const workers = 24
	paths := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stage, err := stageAtomicFile(target, []byte(strings.Repeat(string(rune('a'+i%26)), 4096)), 0o600)
			if err != nil {
				errs <- err
				return
			}
			paths <- stage
		}(i)
	}
	wg.Wait()
	close(paths)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for stage := range paths {
		if seen[stage] {
			t.Fatalf("duplicate stage path %s", stage)
		}
		seen[stage] = true
		info, err := os.Stat(stage)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("invalid stage %s: %v", stage, err)
		}
		_ = os.Remove(stage)
	}
}

func TestAtomicWriteRemovesStageOnSyncAndRenameFailures(t *testing.T) {
	injected := errors.New("injected atomic failure")
	tests := []struct {
		name string
		ops  func(atomicFileOps) atomicFileOps
	}{
		{
			name: "fsync",
			ops: func(ops atomicFileOps) atomicFileOps {
				ops.syncFile = func(*os.File) error { return injected }
				return ops
			},
		},
		{
			name: "rename",
			ops: func(ops atomicFileOps) atomicFileOps {
				ops.rename = func(string, string) error { return injected }
				return ops
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "provider.json")
			if err := os.WriteFile(target, []byte(`{"old":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			err := writeFileAtomicWithOps(target, []byte(`{"new":true}`), 0o600, tc.ops(defaultAtomicFileOps))
			if !errors.Is(err, injected) {
				t.Fatalf("expected injected failure, got %v", err)
			}
			if got := string(mustRead(t, target)); got != `{"old":true}` {
				t.Fatalf("failed write changed target: %s", got)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.Contains(entry.Name(), ".stage-") {
					t.Fatalf("failed write leaked stage %s", entry.Name())
				}
			}
		})
	}
}

func TestValidatedPublicationKeepsOldFileAndSidecarOnFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "geosite.dat")
	sidecar := filepath.Join(dir, ".geosite.stamp")
	if err := os.WriteFile(target, []byte("old-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("old-stamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	validationErr := errors.New("candidate rejected")
	err := publishValidatedFile(dir, target, []byte("new-data"), 0o644, func() bool { return true }, func(string) ([]atomicSidecar, error) {
		return []atomicSidecar{{path: sidecar, body: []byte("new-stamp"), perm: 0o600}}, validationErr
	})
	if !errors.Is(err, validationErr) {
		t.Fatalf("expected validation failure, got %v", err)
	}
	if string(mustRead(t, target)) != "old-data" || string(mustRead(t, sidecar)) != "old-stamp" {
		t.Fatal("failed publication changed the live file or sidecar")
	}
}

func TestAtomicTransactionRecoversPartialPublishToNewGeneration(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "geosite.dat")
	sidecar := filepath.Join(dir, ".geosite.stamp")
	if err := os.WriteFile(target, []byte("old-main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("old-stamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureLegacyAtomicManifest(target, []atomicSidecar{{path: sidecar}}); err != nil {
		t.Fatal(err)
	}
	oldGeneration, present, valid := atomicManifestGeneration(target)
	if !present || !valid || oldGeneration == "" {
		t.Fatal("legacy generation was not initialized")
	}

	err := publishValidatedFileWithHooks(dir, target, []byte("new-main"), 0o644, func() bool { return true },
		func(string) ([]atomicSidecar, error) {
			return []atomicSidecar{{path: sidecar, body: []byte("new-stamp"), perm: 0o600}}, nil
		},
		atomicTransactionHooks{
			afterPublish: func(index int, _ *atomicTransaction) error {
				if index == 0 {
					return fmt.Errorf("%w after main rename", errAtomicTransactionInterrupted)
				}
				return nil
			},
		})
	if !errors.Is(err, errAtomicTransactionInterrupted) {
		t.Fatalf("expected simulated interruption, got %v", err)
	}
	if string(mustRead(t, target)) != "new-main" || string(mustRead(t, sidecar)) != "old-stamp" {
		t.Fatal("fixture did not stop between main and sidecar publishes")
	}
	if _, present, valid := atomicManifestGeneration(target); !present || valid {
		t.Fatal("mixed main/sidecar generation was incorrectly considered committed")
	}

	if err := recoverAtomicTransactions(dir); err != nil {
		t.Fatal(err)
	}
	if string(mustRead(t, target)) != "new-main" || string(mustRead(t, sidecar)) != "new-stamp" {
		t.Fatal("recovery did not roll the transaction forward")
	}
	newGeneration, present, valid := atomicManifestGeneration(target)
	if !present || !valid || newGeneration == oldGeneration {
		t.Fatalf("new generation was not committed: %q %v %v", newGeneration, present, valid)
	}
	assertNoAtomicTransactionFiles(t, dir)
}

func TestAtomicTransactionRecoversAfterSidecarAndManifestStages(t *testing.T) {
	for _, stopAfter := range []int{1, 2} {
		t.Run(fmt.Sprintf("after_%d", stopAfter), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "geosite.dat")
			sidecar := filepath.Join(dir, ".geosite.stamp")
			if err := os.WriteFile(target, []byte("old-main"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sidecar, []byte("old-stamp"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ensureLegacyAtomicManifest(target, []atomicSidecar{{path: sidecar}}); err != nil {
				t.Fatal(err)
			}
			err := publishValidatedFileWithHooks(dir, target, []byte("new-main"), 0o644, func() bool { return true },
				func(string) ([]atomicSidecar, error) {
					return []atomicSidecar{{path: sidecar, body: []byte("new-stamp"), perm: 0o600}}, nil
				},
				atomicTransactionHooks{
					afterPublish: func(index int, txn *atomicTransaction) error {
						if index == stopAfter {
							if stopAfter == 2 {
								// A crash during cleanup may already have removed
								// some backups while the manifest is committed.
								for _, file := range txn.Files {
									if file.Backup != "" && fileMatchesDigest(file.Path, file.SHA256) {
										_ = os.Remove(file.Backup)
										break
									}
								}
							}
							return fmt.Errorf("%w after component %d", errAtomicTransactionInterrupted, index)
						}
						return nil
					},
				})
			if !errors.Is(err, errAtomicTransactionInterrupted) {
				t.Fatalf("expected interruption after component %d, got %v", stopAfter, err)
			}
			if err := recoverAtomicTransactions(dir); err != nil {
				t.Fatal(err)
			}
			if string(mustRead(t, target)) != "new-main" || string(mustRead(t, sidecar)) != "new-stamp" {
				t.Fatal("recovery did not complete the new generation")
			}
			if generation, present, valid := atomicManifestGeneration(target); generation == "" || !present || !valid {
				t.Fatal("recovered transaction did not leave a valid manifest")
			}
			assertNoAtomicTransactionFiles(t, dir)
		})
	}
}

func TestAtomicTransactionRollsBackWhenNewGenerationCannotComplete(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "geoip.metadb")
	sidecar := filepath.Join(dir, ".geoip.stamp")
	if err := os.WriteFile(target, []byte("old-main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("old-stamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureLegacyAtomicManifest(target, []atomicSidecar{{path: sidecar}}); err != nil {
		t.Fatal(err)
	}
	oldGeneration, _, _ := atomicManifestGeneration(target)

	err := publishValidatedFileWithHooks(dir, target, []byte("new-main"), 0o644, func() bool { return true },
		func(string) ([]atomicSidecar, error) {
			return []atomicSidecar{{path: sidecar, body: []byte("new-stamp"), perm: 0o600}}, nil
		},
		atomicTransactionHooks{
			afterJournal: func(txn *atomicTransaction) error {
				for _, file := range txn.Files {
					if file.Path == sidecar {
						if err := os.Remove(file.Stage); err != nil {
							t.Fatal(err)
						}
					}
				}
				return fmt.Errorf("%w before any publish", errAtomicTransactionInterrupted)
			},
		})
	if !errors.Is(err, errAtomicTransactionInterrupted) {
		t.Fatalf("expected simulated interruption, got %v", err)
	}
	if err := recoverAtomicTransactions(dir); err != nil {
		t.Fatal(err)
	}
	if string(mustRead(t, target)) != "old-main" || string(mustRead(t, sidecar)) != "old-stamp" {
		t.Fatal("recovery did not restore the complete old generation")
	}
	generation, present, valid := atomicManifestGeneration(target)
	if !present || !valid || generation != oldGeneration {
		t.Fatalf("old generation was not restored: %q %v %v", generation, present, valid)
	}
	assertNoAtomicTransactionFiles(t, dir)
}

func TestAtomicRecoveryRejectsCorruptJournalWithoutChangingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "geosite.dat")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, ".geosite.dat.txn-corrupt.json")
	if err := os.WriteFile(journal, []byte(`{"version":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverAtomicTransactions(dir); err == nil {
		t.Fatal("corrupt journal unexpectedly recovered")
	}
	if string(mustRead(t, target)) != "keep" {
		t.Fatal("corrupt journal changed the target")
	}
	if _, err := os.Stat(journal); err != nil {
		t.Fatalf("corrupt journal should remain for investigation: %v", err)
	}
}

func TestAtomicRecoveryHandlesCoexistingJournals(t *testing.T) {
	dir := t.TempDir()
	interrupt := func(name string) {
		target := filepath.Join(dir, name)
		sidecar := target + ".stamp"
		if err := os.WriteFile(target, []byte("old-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sidecar, []byte("old-stamp"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ensureLegacyAtomicManifest(target, []atomicSidecar{{path: sidecar}}); err != nil {
			t.Fatal(err)
		}
		err := publishValidatedFileWithHooks(dir, target, []byte("new-"+name), 0o644, func() bool { return true },
			func(string) ([]atomicSidecar, error) {
				return []atomicSidecar{{path: sidecar, body: []byte("new-stamp"), perm: 0o600}}, nil
			},
			atomicTransactionHooks{afterPublish: func(index int, _ *atomicTransaction) error {
				if index == 0 {
					return fmt.Errorf("%w", errAtomicTransactionInterrupted)
				}
				return nil
			}})
		if !errors.Is(err, errAtomicTransactionInterrupted) {
			t.Fatalf("interrupt %s: %v", name, err)
		}
	}
	interrupt("one.dat")
	interrupt("two.dat")
	if err := recoverAtomicTransactions(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one.dat", "two.dat"} {
		target := filepath.Join(dir, name)
		if string(mustRead(t, target)) != "new-"+name || string(mustRead(t, target+".stamp")) != "new-stamp" {
			t.Fatalf("%s was not recovered from its journal", name)
		}
	}
	assertNoAtomicTransactionFiles(t, dir)
}

func TestAtomicTransactionPublishFailureRollsBackSynchronously(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "anti-ad.mrs")
	sidecar := filepath.Join(dir, "anti-ad.json")
	if err := os.WriteFile(target, []byte("old-main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("old-meta"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureLegacyAtomicManifest(target, []atomicSidecar{{path: sidecar}}); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected publish failure")
	err := publishValidatedFileWithHooks(dir, target, []byte("new-main"), 0o644, func() bool { return true },
		func(string) ([]atomicSidecar, error) {
			return []atomicSidecar{{path: sidecar, body: []byte("new-meta"), perm: 0o644}}, nil
		},
		atomicTransactionHooks{
			beforePublish: func(index int, _ *atomicTransaction) error {
				if index == 0 {
					return injected
				}
				return nil
			},
		})
	if !errors.Is(err, injected) {
		t.Fatalf("expected publish failure, got %v", err)
	}
	if string(mustRead(t, target)) != "old-main" || string(mustRead(t, sidecar)) != "old-meta" {
		t.Fatal("synchronous publish failure did not roll back the old generation")
	}
	assertNoAtomicTransactionFiles(t, dir)
}

func assertNoAtomicTransactionFiles(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(entry.Name(), ".txn-") || strings.Contains(entry.Name(), ".stage-") {
			t.Fatalf("transaction artifact was not cleaned: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProviderWatcherNeverSeesPartialJSONDuringWriteAndCleanup(t *testing.T) {
	a := newBackendTestApp(t)
	a.mu.Lock()
	a.subs = []Sub{{ID: "s_watch", Name: "watcher", Enabled: true}}
	a.mu.Unlock()
	target := a.providerPath("s_watch")
	if err := writeFileAtomic(target, []byte(`{"proxies":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("x", 512<<10)
	var invalid, reads atomic.Int64
	stop := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		for {
			select {
			case <-stop:
				var final map[string]any
				if b, err := os.ReadFile(target); err == nil && json.Unmarshal(b, &final) == nil {
					return
				}
				invalid.Add(1)
				return
			default:
			}
			b, err := os.ReadFile(target)
			reads.Add(1)
			var doc map[string]any
			if err != nil || json.Unmarshal(b, &doc) != nil {
				invalid.Add(1)
				return
			}
		}
	}()
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		for i := 0; i < 4; i++ {
			a.CleanupStorage()
		}
	}()
	for i := 0; i < 20; i++ {
		body := []byte(`{"proxies":[{"name":"` + large + `","type":"ss","server":"example.invalid"}]}`)
		if err := writeFileAtomic(target, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	watcher.Wait()
	<-cleanupDone
	if invalid.Load() != 0 {
		t.Fatalf("provider watcher observed %d partial reads out of %d", invalid.Load(), reads.Load())
	}
	var final map[string]any
	if err := readJSON(target, &final); err != nil {
		t.Fatalf("final provider is not valid JSON: %v", err)
	}
}
