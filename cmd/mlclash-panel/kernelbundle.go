package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type kernelExpectation struct {
	KernelSHA256    string
	KernelSize      int64
	BuildInfoSHA256 string
	BuildInfoSize   int64
}

type kernelInstalledState struct {
	KernelSHA256    string `json:"kernelSha256"`
	BuildInfoSHA256 string `json:"buildInfoSha256,omitempty"`
	Version         string `json:"version"`
	Time            int64  `json:"time"`
}

type kernelInstallHooks struct {
	// 测试注入点：模拟 kernel 已改名、buildinfo 尚未提交时失败。
	BetweenRenames func() error
	// 测试注入点：模拟最终复验后发现异常。
	AfterFinalVerify func() error
	// 仅测试崩溃恢复：在 kernel rename 后直接返回，不执行内存内回滚。
	LeavePendingBetweenRenames bool
}

type kernelCommitResult struct {
	State        kernelInstalledState
	Backup       *kernelBackup
	PreviousMeta *kernelBackup
	Journal      *kernelJournal
}

func (a *App) kernelBuildInfoPath() string { return a.mihomoPath + ".buildinfo" }
func (a *App) kernelRecordPath() string    { return a.mihomoPath + ".sha256" }

func kernelRecordBytes(kernelSHA, infoSHA string) []byte {
	return []byte(fmt.Sprintf("kernel=%s\nbuildinfo=%s\n", kernelSHA, infoSHA))
}

func (a *App) installedStatePath() string {
	return filepath.Join(a.kernelDir(), "installed.json")
}

func (a *App) recordKernelState(state kernelInstalledState) {
	_ = os.MkdirAll(a.kernelDir(), 0o755)
	_ = writeJSONAtomic(a.installedStatePath(), state)
}

func (a *App) recordBackupState(kb *kernelBackup) {
	if kb == nil {
		_ = os.Remove(a.installedStatePath())
		return
	}
	a.recordKernelState(kernelInstalledState{
		KernelSHA256: kb.KernelSHA256, BuildInfoSHA256: kb.BuildInfoSHA256,
		Version: kb.Version, Time: kb.Time,
	})
}

func verifyKernelExpectation(kernel, info []byte, expect kernelExpectation) error {
	if expect.KernelSHA256 != "" {
		if err := verifySHA256Bytes(kernel, expect.KernelSHA256); err != nil {
			return err
		}
	}
	if expect.KernelSize > 0 && int64(len(kernel)) != expect.KernelSize {
		return fmt.Errorf("内核大小不符：%d != %d", len(kernel), expect.KernelSize)
	}
	if expect.BuildInfoSHA256 != "" {
		if info == nil {
			return fmt.Errorf("缺少固定 buildinfo")
		}
		if err := verifySHA256Bytes(info, expect.BuildInfoSHA256); err != nil {
			return fmt.Errorf("buildinfo %w", err)
		}
	}
	if expect.BuildInfoSize > 0 && int64(len(info)) != expect.BuildInfoSize {
		return fmt.Errorf("buildinfo 大小不符：%d != %d", len(info), expect.BuildInfoSize)
	}
	if info != nil && expect.BuildInfoSHA256 != "" {
		if err := validateKernelBuildInfo(info); err != nil {
			return err
		}
	}
	return nil
}

func validateKernelBuildInfo(info []byte) error {
	text := string(info)
	required := []string{
		"go_version=go1.26.12\n",
		"\tbuild\t-tags=with_low_memory,no_fake_tcp,no_tailscale,no_easytier,no_zerotier\n",
		"\tbuild\tCGO_ENABLED=0\n",
		"\tbuild\tGOOS=linux\n",
		"\tbuild\tGOARCH=arm\n",
		"\tbuild\tGOARM=7\n",
		"\tbuild\tvcs.revision=af0c8cd6fe314e01cad8bb6bfbe3df717262a1a0\n",
		"\tbuild\tvcs.modified=false\n",
	}
	for _, want := range required {
		if !strings.Contains(text, want) {
			return fmt.Errorf("buildinfo 缺少或改变了固定字段：%q", strings.TrimSpace(want))
		}
	}
	return nil
}

func writeKernelStage(dir, pattern string, data []byte, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(name)
	}
	if err := f.Chmod(mode); err != nil {
		cleanup()
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return "", err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func verifyStagedBytes(path string, want []byte, wantSHA string) error {
	got, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("stage 内容在复制后发生变化：%s", path)
	}
	if err := verifySHA256Bytes(got, wantSHA); err != nil {
		return fmt.Errorf("stage 复验失败：%w", err)
	}
	return nil
}

func (a *App) stageKernelBundle(kernel, info []byte, expect kernelExpectation, hooks kernelInstallHooks) (string, string, error) {
	if err := inspectELF(kernel); err != nil {
		return "", "", err
	}
	if err := verifyKernelExpectation(kernel, info, expect); err != nil {
		return "", "", err
	}
	destDir := filepath.Dir(a.mihomoPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", "", err
	}
	kernelSHA := sha256Bytes(kernel)
	stageKernel, err := writeKernelStage(destDir, ".mihomo.kernel.new-*", kernel, 0o755)
	if err != nil {
		return "", "", fmt.Errorf("写目的目录 kernel stage 失败：%w", err)
	}
	stageInfo := ""
	if info != nil {
		stageInfo, err = writeKernelStage(destDir, ".mihomo.buildinfo.new-*", info, 0o644)
		if err != nil {
			_ = os.Remove(stageKernel)
			return "", "", fmt.Errorf("写目的目录 buildinfo stage 失败：%w", err)
		}
	}
	cleanup := func() {
		_ = os.Remove(stageKernel)
		if stageInfo != "" {
			_ = os.Remove(stageInfo)
		}
	}
	if err := verifyStagedBytes(stageKernel, kernel, kernelSHA); err != nil {
		cleanup()
		return "", "", err
	}
	if info != nil {
		if err := verifyStagedBytes(stageInfo, info, sha256Bytes(info)); err != nil {
			cleanup()
			return "", "", err
		}
	}
	if err := syncDirectory(destDir); err != nil {
		cleanup()
		return "", "", fmt.Errorf("fsync 目的目录 stage 失败：%w", err)
	}
	if _, err := a.readKernelVersion(stageKernel); err != nil {
		cleanup()
		return "", "", fmt.Errorf("stage 内核无法执行：%w", err)
	}
	if err := a.appReloadDryRun(stageKernel); err != nil {
		cleanup()
		return "", "", fmt.Errorf("stage 内核不接受当前配置：%w", err)
	}
	if hooks.BetweenRenames == nil {
		return stageKernel, stageInfo, nil
	}
	return stageKernel, stageInfo, nil
}

func (a *App) finalKernelState(state kernelInstalledState) error {
	kernelSHA := sha256File(a.mihomoPath)
	if kernelSHA == "" || kernelSHA != state.KernelSHA256 {
		return fmt.Errorf("最终 kernel SHA 不符：%s != %s", kernelSHA, state.KernelSHA256)
	}
	if state.BuildInfoSHA256 != "" {
		info, err := os.ReadFile(a.kernelBuildInfoPath())
		if err != nil {
			return fmt.Errorf("最终 buildinfo 不可读：%w", err)
		}
		if got := sha256Bytes(info); got != state.BuildInfoSHA256 {
			return fmt.Errorf("最终 buildinfo SHA 不符：%s != %s", got, state.BuildInfoSHA256)
		}
	} else if fileExists(a.kernelBuildInfoPath()) {
		return fmt.Errorf("未认证内核仍残留旧 buildinfo")
	}
	wantRecord := kernelRecordBytes(state.KernelSHA256, state.BuildInfoSHA256)
	gotRecord, err := os.ReadFile(a.kernelRecordPath())
	if err != nil || !bytes.Equal(gotRecord, wantRecord) {
		return fmt.Errorf("最终实际 SHA 记录缺失或与文件不符")
	}
	return nil
}

func (a *App) restoreKernelBackup(kb *kernelBackup) error {
	if kb == nil {
		return a.removeKernelInstallationForRestore()
	}
	kernel, err := os.ReadFile(kb.Path)
	if err != nil {
		return fmt.Errorf("读取旧 kernel 备份失败：%w", err)
	}
	stageKernel, err := writeKernelStage(filepath.Dir(a.mihomoPath), ".mihomo.kernel.rollback-*", kernel, 0o755)
	if err != nil {
		return err
	}
	defer os.Remove(stageKernel)
	if err := verifyStagedBytes(stageKernel, kernel, kb.KernelSHA256); err != nil {
		return err
	}
	stageInfo := ""
	stageRecord := ""
	if kb.BuildInfoPath != "" {
		info, err := os.ReadFile(kb.BuildInfoPath)
		if err != nil {
			return err
		}
		stageInfo, err = writeKernelStage(filepath.Dir(a.mihomoPath), ".mihomo.buildinfo.rollback-*", info, 0o644)
		if err != nil {
			return err
		}
		defer os.Remove(stageInfo)
		if err := verifyStagedBytes(stageInfo, info, kb.BuildInfoSHA256); err != nil {
			return err
		}
	}
	if kb.RecordPath != "" {
		record, err := os.ReadFile(kb.RecordPath)
		if err != nil {
			return err
		}
		stageRecord, err = writeKernelStage(filepath.Dir(a.mihomoPath), ".mihomo.sha256.rollback-*", record, 0o644)
		if err != nil {
			return err
		}
		defer os.Remove(stageRecord)
		if err := verifyStagedBytes(stageRecord, record, kb.RecordSHA256); err != nil {
			return err
		}
	} else {
		record := kernelRecordBytes(kb.KernelSHA256, kb.BuildInfoSHA256)
		stageRecord, err = writeKernelStage(filepath.Dir(a.mihomoPath), ".mihomo.sha256.rollback-*", record, 0o644)
		if err != nil {
			return err
		}
		defer os.Remove(stageRecord)
		if err := verifyStagedBytes(stageRecord, record, sha256Bytes(record)); err != nil {
			return err
		}
	}
	if err := os.Rename(stageKernel, a.mihomoPath); err != nil {
		return err
	}
	if stageInfo != "" {
		if err := os.Rename(stageInfo, a.kernelBuildInfoPath()); err != nil {
			return err
		}
	} else {
		_ = os.Remove(a.kernelBuildInfoPath())
	}
	if err := os.Rename(stageRecord, a.kernelRecordPath()); err != nil {
		return err
	}
	return a.finalKernelState(kernelInstalledState{
		KernelSHA256: kb.KernelSHA256, BuildInfoSHA256: kb.BuildInfoSHA256, Version: kb.Version,
	})
}

func (a *App) removeKernelInstallationForRestore() error {
	var failures []string
	for _, path := range []string{a.mihomoPath, a.kernelBuildInfoPath(), a.kernelRecordPath()} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Sprintf("删除 %s 失败：%v", path, err))
		}
	}
	dir := filepath.Dir(a.mihomoPath)
	if err := syncDirectory(dir); err != nil {
		failures = append(failures, fmt.Sprintf("fsync 目录失败：%v", err))
	}
	for _, path := range []string{a.mihomoPath, a.kernelBuildInfoPath(), a.kernelRecordPath()} {
		if _, err := os.Lstat(path); err == nil {
			failures = append(failures, fmt.Sprintf("回滚后仍有残留：%s", path))
		} else if !os.IsNotExist(err) {
			failures = append(failures, fmt.Sprintf("复验 %s 失败：%v", path, err))
		}
	}
	// 持久状态与旧组合记录不应伪装成已安装内核。
	if err := os.Remove(a.installedStatePath()); err != nil && !os.IsNotExist(err) {
		failures = append(failures, fmt.Sprintf("清理 installed state 失败：%v", err))
	}
	if len(failures) > 0 {
		return fmt.Errorf("首次安装回滚未完全成功：%s", strings.Join(failures, "；"))
	}
	return nil
}

// commitKernelBundle 把已经验证的两个文件写入目的目录 stage、复验、备份旧对，
// 再用同目录 rename 提交。任何提交或最终复验失败都会恢复旧 kernel+buildinfo。
func (a *App) commitKernelBundle(kernel, info []byte, expect kernelExpectation, oldWasRunning bool, hooks kernelInstallHooks) (*kernelCommitResult, *installError) {
	stageKernel, stageInfo, err := a.stageKernelBundle(kernel, info, expect, hooks)
	if err != nil {
		return nil, &installError{400, err.Error()}
	}
	preservePending := false
	stageRecord := ""
	defer func() {
		if preservePending {
			return
		}
		_ = os.Remove(stageKernel)
		if stageInfo != "" {
			_ = os.Remove(stageInfo)
		}
		if stageRecord != "" {
			_ = os.Remove(stageRecord)
		}
	}()
	statePreview := kernelInstalledState{KernelSHA256: sha256Bytes(kernel)}
	if info != nil {
		statePreview.BuildInfoSHA256 = sha256Bytes(info)
	}
	recordData := kernelRecordBytes(statePreview.KernelSHA256, statePreview.BuildInfoSHA256)
	stageRecord, err = writeKernelStage(filepath.Dir(a.mihomoPath), ".mihomo.sha256.new-*", recordData, 0o644)
	if err != nil {
		return nil, &installError{500, "写实际 SHA 记录 stage 失败：" + err.Error()}
	}
	if err := verifyStagedBytes(stageRecord, recordData, sha256Bytes(recordData)); err != nil {
		return nil, &installError{500, "实际 SHA 记录 stage 复验失败：" + err.Error()}
	}
	if err := syncDirectory(filepath.Dir(a.mihomoPath)); err != nil {
		return nil, &installError{500, "fsync 实际 SHA 记录 stage 失败：" + err.Error()}
	}

	previousMeta := a.loadBackupMeta()
	backup, err := a.backupCurrentKernel()
	if err != nil {
		return nil, &installError{500, "备份旧 kernel/buildinfo 失败：" + err.Error()}
	}
	txDir, err := a.newKernelJournalDir()
	if err != nil {
		return nil, &installError{500, "创建持久事务目录失败：" + err.Error()}
	}
	journal := &kernelJournal{
		ID:             filepath.Base(txDir),
		Dir:            txDir,
		Phase:          kernelJournalPrepared,
		New:            statePreview,
		StageKernel:    stageKernel,
		StageBuildInfo: stageInfo,
		StageRecord:    stageRecord,
		OldWasRunning:  oldWasRunning,
		PreviousMeta:   previousMeta,
	}
	if backup != nil {
		journal.HasOldKernel = true
		journal.Old.Version = backup.Version
		journal.Old.Time = backup.Time
		journal.Old.KernelSHA256, err = copyKernelFileDurable(a.mihomoPath, filepath.Join(txDir, "old.kernel"), 0o755)
		if err != nil {
			_ = os.RemoveAll(txDir)
			return nil, &installError{500, "持久备份旧 kernel 失败：" + err.Error()}
		}
		journal.Old.Path = filepath.Join(txDir, "old.kernel")
		if fileExists(a.kernelBuildInfoPath()) {
			journal.Old.BuildInfoSHA256, err = copyKernelFileDurable(a.kernelBuildInfoPath(), filepath.Join(txDir, "old.buildinfo"), 0o644)
			if err != nil {
				_ = os.RemoveAll(txDir)
				return nil, &installError{500, "持久备份旧 buildinfo 失败：" + err.Error()}
			}
			journal.Old.BuildInfoPath = filepath.Join(txDir, "old.buildinfo")
		}
		if fileExists(a.kernelRecordPath()) {
			journal.Old.RecordSHA256, err = copyKernelFileDurable(a.kernelRecordPath(), filepath.Join(txDir, "old.sha256"), 0o644)
			if err != nil {
				_ = os.RemoveAll(txDir)
				return nil, &installError{500, "持久备份旧 SHA 记录失败：" + err.Error()}
			}
			journal.Old.RecordPath = filepath.Join(txDir, "old.sha256")
		}
	}
	if err := writeKernelJournal(txDir, journal); err != nil {
		_ = os.RemoveAll(txDir)
		return nil, &installError{500, "写内核事务 journal 失败：" + err.Error()}
	}
	restorePrevious := func() error {
		var old *kernelBackup
		if journal.HasOldKernel {
			old = &journal.Old
		}
		if err := a.restoreKernelBackup(old); err != nil {
			preservePending = true
			journal.Phase = kernelJournalRollbackFailed
			journal.Error = "同步提交失败后恢复旧组合失败：" + err.Error()
			if persistErr := a.persistKernelJournal(journal); persistErr != nil {
				journal.Error += "；写 rollback_failed journal 失败：" + persistErr.Error()
			}
			return fmt.Errorf("%s", journal.Error)
		}
		a.saveBackupMeta(previousMeta)
		if err := syncDirectory(filepath.Dir(a.mihomoPath)); err != nil {
			preservePending = true
			journal.Phase = kernelJournalRollbackFailed
			journal.Error = "旧组合文件已恢复但 fsync 失败：" + err.Error()
			_ = a.persistKernelJournal(journal)
			return fmt.Errorf("%s", journal.Error)
		}
		journal.Phase = kernelJournalRolledBack
		journal.Error = ""
		if err := a.persistKernelJournal(journal); err != nil {
			preservePending = true
			return fmt.Errorf("旧组合已恢复但持久记录 rolled_back 失败：%w", err)
		}
		if err := os.RemoveAll(txDir); err != nil {
			preservePending = true
			return fmt.Errorf("旧组合已恢复但清理事务目录失败：%w", err)
		}
		return nil
	}
	abortWithRestore := func(code int, prefix string, cause error) *installError {
		if restoreErr := restorePrevious(); restoreErr != nil {
			return &installError{500, prefix + "；旧组合恢复失败，事务保持 rollback_failed：" + restoreErr.Error()}
		}
		return &installError{code, prefix + "：" + cause.Error()}
	}

	journal.Phase = kernelJournalCommitting
	if err := writeKernelJournal(txDir, journal); err != nil {
		_ = os.RemoveAll(txDir)
		return nil, &installError{500, "持久记录 commit 阶段失败：" + err.Error()}
	}
	if err := os.Rename(stageKernel, a.mihomoPath); err != nil {
		return nil, abortWithRestore(500, "提交 kernel stage 失败", err)
	}
	if err := syncDirectory(filepath.Dir(a.mihomoPath)); err != nil {
		return nil, abortWithRestore(500, "fsync kernel 提交失败", err)
	}
	if hooks.BetweenRenames != nil {
		if err := hooks.BetweenRenames(); err != nil {
			if hooks.LeavePendingBetweenRenames {
				preservePending = true
				return nil, &installError{500, "模拟崩溃：内核事务保持未决"}
			}
			return nil, abortWithRestore(500, "提交 buildinfo 前失败", err)
		}
	}
	if info != nil {
		if err := os.Rename(stageInfo, a.kernelBuildInfoPath()); err != nil {
			return nil, abortWithRestore(500, "提交 buildinfo stage 失败", err)
		}
	} else if err := os.Remove(a.kernelBuildInfoPath()); err != nil && !os.IsNotExist(err) {
		return nil, abortWithRestore(500, "清理不匹配的旧 buildinfo 失败", err)
	}
	if err := os.Rename(stageRecord, a.kernelRecordPath()); err != nil {
		return nil, abortWithRestore(500, "提交实际 SHA 记录失败", err)
	}
	if err := syncDirectory(filepath.Dir(a.mihomoPath)); err != nil {
		return nil, abortWithRestore(500, "fsync 内核组合提交失败", err)
	}
	_ = os.Chmod(a.mihomoPath, 0o755)
	_ = os.Chmod(a.kernelBuildInfoPath(), 0o644)

	ver, err := a.readKernelVersion(a.mihomoPath)
	if err != nil {
		return nil, abortWithRestore(400, "提交后的内核无法执行", err)
	}
	state := kernelInstalledState{
		KernelSHA256: sha256File(a.mihomoPath), Version: ver, Time: time.Now().Unix(),
	}
	if info != nil {
		state.BuildInfoSHA256 = sha256File(a.kernelBuildInfoPath())
	}
	if err := a.finalKernelState(state); err != nil {
		return nil, abortWithRestore(500, "最终 SHA/buildinfo 复验失败", err)
	}
	if hooks.AfterFinalVerify != nil {
		if err := hooks.AfterFinalVerify(); err != nil {
			return nil, abortWithRestore(500, "最终复验后失败", err)
		}
	}
	journal.New = state
	journal.Phase = kernelJournalCommitted
	if err := writeKernelJournal(txDir, journal); err != nil {
		return nil, abortWithRestore(500, "持久记录 committed 阶段失败", err)
	}
	_ = removeIfExists(filepath.Join(a.dataDir, ".config.stamp"))
	a.recordKernelState(state)
	return &kernelCommitResult{State: state, Backup: backup, PreviousMeta: previousMeta, Journal: journal}, nil
}
