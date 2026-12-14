package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	kernelJournalPrepared       = "prepared"
	kernelJournalCommitting     = "committing"
	kernelJournalCommitted      = "committed"
	kernelJournalRollbackFailed = "rollback_failed"
	kernelJournalRolledBack     = "rolled_back"
	kernelJournalDone           = "done"
)

type kernelJournal struct {
	Dir            string               `json:"-"`
	ID             string               `json:"id"`
	Phase          string               `json:"phase"`
	Old            kernelBackup         `json:"old"`
	HasOldKernel   bool                 `json:"hasOldKernel"`
	New            kernelInstalledState `json:"new"`
	StageKernel    string               `json:"stageKernel"`
	StageBuildInfo string               `json:"stageBuildInfo,omitempty"`
	StageRecord    string               `json:"stageRecord"`
	OldWasRunning  bool                 `json:"oldWasRunning"`
	PreviousMeta   *kernelBackup        `json:"previousMeta,omitempty"`
	Error          string               `json:"error,omitempty"`
	UpdatedAt      int64                `json:"updatedAt"`
}

func (a *App) kernelTransactionRoot() string { return filepath.Join(a.dataDir, "kernel-txn") }
func (a *App) kernelLockPath() string        { return filepath.Join(a.kernelTransactionRoot(), "update.lock") }
func kernelJournalPath(dir string) string    { return filepath.Join(dir, "journal.json") }

func (a *App) newKernelJournalDir() (string, error) {
	root := a.kernelTransactionRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(root, "txn-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := syncDirectory(root); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func writeKernelJournal(dir string, j *kernelJournal) error {
	j.UpdatedAt = time.Now().Unix()
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	stage, err := writeKernelStage(dir, ".journal-*", data, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if err := os.Rename(stage, kernelJournalPath(dir)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func readKernelJournal(dir string) (*kernelJournal, error) {
	data, err := os.ReadFile(kernelJournalPath(dir))
	if err != nil {
		return nil, err
	}
	var j kernelJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, err
	}
	if j.ID == "" || j.Phase == "" {
		return nil, fmt.Errorf("journal 缺少 id/phase")
	}
	j.Dir = dir
	return &j, nil
}

func copyKernelFileDurable(src, dst string, mode os.FileMode) (string, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(dst)
	stage, err := writeKernelStage(dir, ".journal-copy-*", data, mode)
	if err != nil {
		return "", err
	}
	defer os.Remove(stage)
	if err := os.Rename(stage, dst); err != nil {
		return "", err
	}
	if err := syncDirectory(dir); err != nil {
		return "", err
	}
	return sha256Bytes(data), nil
}

func startOldKernelVerified(runtime kernelRuntime, expectedVersion string) error {
	action, actualVersion, err := runtime.StartAndVerify()
	if err != nil {
		return err
	}
	if action != actionCompleted {
		return fmt.Errorf("旧核启动动作未完成：%v", action)
	}
	if !kernelVersionsEqual(expectedVersion, actualVersion) {
		return fmt.Errorf("旧核版本不符：期望 %q，API 返回 %q", expectedVersion, actualVersion)
	}
	return nil
}

func (a *App) rollbackAndRestartKernelJournal(j *kernelJournal, runtime kernelRuntime) error {
	restore := func() error {
		var old *kernelBackup
		if j.HasOldKernel {
			old = &j.Old
		}
		if err := a.restoreKernelBackup(old); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(a.mihomoPath)); err != nil {
			return err
		}
		return nil
	}
	if err := restore(); err != nil {
		j.Phase = kernelJournalRollbackFailed
		j.Error = "恢复旧 kernel/buildinfo 失败：" + err.Error()
		_ = a.persistKernelJournal(j)
		return err
	}
	if j.OldWasRunning {
		_ = runtime.Stop()
		if err := startOldKernelVerified(runtime, j.Old.Version); err != nil {
			// 回滚后旧核启动失败：明确落 failed，再恢复一次同一旧组合并重试。
			j.Phase = kernelJournalRollbackFailed
			j.Error = "旧核首次恢复后启动/探测失败：" + err.Error()
			if persistErr := a.persistKernelJournal(j); persistErr != nil {
				return fmt.Errorf("%s；写 failed journal 失败：%v", j.Error, persistErr)
			}
			if restoreErr := restore(); restoreErr != nil {
				j.Error += "；再次恢复文件失败：" + restoreErr.Error()
			} else {
				_ = runtime.Stop()
				if retryErr := startOldKernelVerified(runtime, j.Old.Version); retryErr != nil {
					j.Error += "；再次恢复后旧核仍不可达：" + retryErr.Error()
				} else {
					j.Error = ""
				}
			}
			if j.Error != "" {
				if persistErr := a.persistKernelJournal(j); persistErr != nil {
					return fmt.Errorf("%s；写 failed journal 失败：%v", j.Error, persistErr)
				}
				return fmt.Errorf("%s", j.Error)
			}
		}
	}
	a.saveBackupMeta(j.PreviousMeta)
	if j.HasOldKernel {
		a.recordBackupState(&j.Old)
	} else {
		a.recordBackupState(nil)
	}
	j.Phase = kernelJournalDone
	j.Error = ""
	if err := a.persistKernelJournal(j); err != nil {
		return err
	}
	return os.RemoveAll(j.Dir)
}

func (a *App) persistKernelJournal(j *kernelJournal) error {
	dir := j.Dir
	if dir == "" {
		dir = a.kernelJournalDirForID(j.ID)
		j.Dir = dir
	}
	if dir == "" {
		return fmt.Errorf("找不到内核事务目录：%s", j.ID)
	}
	return writeKernelJournal(dir, j)
}

func (a *App) completeKernelJournal(j *kernelJournal) error {
	if j == nil {
		return nil
	}
	j.Phase = kernelJournalDone
	j.Error = ""
	if err := a.persistKernelJournal(j); err != nil {
		return err
	}
	return os.RemoveAll(j.Dir)
}

func (a *App) kernelJournalDirForID(id string) string {
	entries, _ := os.ReadDir(a.kernelTransactionRoot())
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "txn-") {
			continue
		}
		dir := filepath.Join(a.kernelTransactionRoot(), e.Name())
		j, err := readKernelJournal(dir)
		if err == nil && j.ID == id {
			return dir
		}
	}
	return ""
}

func (a *App) currentPendingKernelJournal() *kernelJournal {
	entries, _ := os.ReadDir(a.kernelTransactionRoot())
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "txn-") {
			continue
		}
		j, err := readKernelJournal(filepath.Join(a.kernelTransactionRoot(), e.Name()))
		if err == nil && j.Phase != kernelJournalDone && j.Phase != kernelJournalRolledBack {
			return j
		}
	}
	return nil
}

func (a *App) recoverPendingKernelTransactionsLocked(runtime kernelRuntime) (bool, error) {
	root := a.kernelTransactionRoot()
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	recovered := false
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "txn-") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		j, err := readKernelJournal(dir)
		if err != nil {
			if os.IsNotExist(err) {
				_ = os.RemoveAll(dir)
				continue
			}
			return recovered, fmt.Errorf("读取未决内核事务失败：%w", err)
		}
		recovered = true
		if j.Phase == kernelJournalDone || j.Phase == kernelJournalRolledBack {
			if err := os.RemoveAll(dir); err != nil {
				return recovered, err
			}
			continue
		}
		if err := a.rollbackAndRestartKernelJournal(j, runtime); err != nil {
			return recovered, err
		}
	}
	// journal 写入前可能留下目的目录 stage；有未决 journal 时由恢复先处理，不能误删已引用文件。
	dir := filepath.Dir(a.mihomoPath)
	for _, pattern := range []string{".mihomo.kernel.new-*", ".mihomo.buildinfo.new-*", ".mihomo.sha256.new-*", ".mihomo.kernel.rollback-*", ".mihomo.buildinfo.rollback-*", ".mihomo.sha256.rollback-*"} {
		paths, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, path := range paths {
			_ = os.Remove(path)
		}
	}
	return recovered, nil
}
