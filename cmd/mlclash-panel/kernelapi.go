package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxKernelUpload = 96 << 20 // mihomo 未压缩 56MB，留余量

type kernelInfo struct {
	Path              string `json:"path"`
	Version           string `json:"version"`
	Size              int64  `json:"size"`
	SHA256            string `json:"sha256"`
	BuildInfoSHA256   string `json:"buildInfoSha256,omitempty"`
	ModTime           int64  `json:"modTime"`
	BackupVer         string `json:"backupVersion,omitempty"`
	BackupTime        int64  `json:"backupTime,omitempty"`
	TransactionStatus string `json:"transactionStatus,omitempty"`
	TransactionError  string `json:"transactionError,omitempty"`
}

type kernelBackup struct {
	Path            string `json:"path"`
	KernelSHA256    string `json:"kernelSha256"`
	BuildInfoPath   string `json:"buildInfoPath,omitempty"`
	BuildInfoSHA256 string `json:"buildInfoSha256,omitempty"`
	RecordPath      string `json:"recordPath,omitempty"`
	RecordSHA256    string `json:"recordSha256,omitempty"`
	Version         string `json:"version"`
	Time            int64  `json:"time"`
}

func (a *App) kernelDir() string { return filepath.Join(a.dataDir, "kernel") }
func (a *App) backupMetaPath() string {
	return filepath.Join(a.kernelDir(), "backup.json")
}

func (a *App) kernelMaintenanceTarget() *engineTicket {
	if a.kernelTargetOverride != nil {
		return a.kernelTargetOverride
	}
	return a.engine.maintenanceTarget()
}

// readKernelVersion 跑 `mihomo -v` 取第一行。
func (a *App) readKernelVersion(path string) (string, error) {
	out, err := run(20*time.Second, path, "-v")
	line := strings.TrimSpace(out)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if err != nil {
		if line == "" {
			return "", fmt.Errorf("无法执行内核：%v", err)
		}
		return "", fmt.Errorf("内核执行失败：%s", line)
	}
	if line == "" {
		return "", fmt.Errorf("内核没有返回版本信息")
	}
	return line, nil
}

func sha256File(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sha256Bytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// inspectELF 检查是否是 32 位 ARM Linux 可执行文件。
// 返回错误说明原因；MLCLASH_TEST_KERNEL=1 时跳过架构校验（仅本地调试用）。
func inspectELF(b []byte) error {
	if os.Getenv("MLCLASH_TEST_KERNEL") == "1" {
		return nil
	}
	if len(b) < 64 {
		return fmt.Errorf("文件太小，不是有效的可执行文件")
	}
	if !bytes.Equal(b[:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return fmt.Errorf("不是 ELF 文件（请上传 mihomo 的 linux-armv7 版本，不要传 .zip/.rar）")
	}
	if b[4] != 1 {
		return fmt.Errorf("不是 32 位 ELF（当前是 64 位，请下载 linux-armv7 而不是 linux-arm64）")
	}
	machine := binary.LittleEndian.Uint16(b[18:20])
	if machine != 40 {
		return fmt.Errorf("不是 ARM 架构（ELF machine=%d，期望 40）", machine)
	}
	// 注意：UPX 压缩过的 mihomo 没有 section header，属正常情况，不做进一步要求
	return nil
}

// maybeGunzip 处理 GitHub release 的 .gz 包。
func maybeGunzip(b []byte) ([]byte, bool, error) {
	if len(b) > 2 && b[0] == 0x1f && b[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, true, fmt.Errorf("gzip 解压失败：%v", err)
		}
		defer zr.Close()
		out, err := io.ReadAll(io.LimitReader(zr, maxKernelUpload))
		if err != nil {
			return nil, true, fmt.Errorf("gzip 解压失败：%v", err)
		}
		return out, true, nil
	}
	return b, false, nil
}

func (a *App) loadBackupMeta() *kernelBackup {
	var kb kernelBackup
	if err := readJSON(a.backupMetaPath(), &kb); err != nil || kb.Path == "" {
		return nil
	}
	if !fileExists(kb.Path) {
		return nil
	}
	if kb.BuildInfoPath != "" && !fileExists(kb.BuildInfoPath) {
		return nil
	}
	if kb.RecordPath != "" && !fileExists(kb.RecordPath) {
		return nil
	}
	if kb.KernelSHA256 == "" {
		kb.KernelSHA256 = sha256File(kb.Path)
	}
	if kb.KernelSHA256 == "" {
		return nil
	}
	if kb.BuildInfoPath != "" && kb.BuildInfoSHA256 == "" {
		kb.BuildInfoSHA256 = sha256File(kb.BuildInfoPath)
	}
	if kb.RecordPath != "" && kb.RecordSHA256 == "" {
		kb.RecordSHA256 = sha256File(kb.RecordPath)
	}
	return &kb
}

func (a *App) saveBackupMeta(kb *kernelBackup) {
	if kb == nil {
		_ = os.Remove(a.backupMetaPath())
		return
	}
	_ = os.MkdirAll(a.kernelDir(), 0o755)
	_ = writeJSONAtomic(a.backupMetaPath(), kb)
}

func (a *App) currentKernelInfo() kernelInfo {
	fi, _ := os.Stat(a.mihomoPath)
	key := ""
	if fi != nil {
		key = fmt.Sprintf("%s|%d|%d", a.mihomoPath, fi.Size(), fi.ModTime().Unix())
	}

	a.kinfoMu.Lock()
	info := a.kinfoInfo
	cached := key != "" && a.kinfoKey == key
	a.kinfoMu.Unlock()

	if !cached {
		info = kernelInfo{Path: a.mihomoPath}
		if fi != nil {
			info.Size = fi.Size()
			info.ModTime = fi.ModTime().Unix()
		}
		if v, err := a.readKernelVersion(a.mihomoPath); err == nil {
			info.Version = v
		}
		info.SHA256 = sha256File(a.mihomoPath)
		info.BuildInfoSHA256 = sha256File(a.kernelBuildInfoPath())
		if key != "" {
			a.kinfoMu.Lock()
			a.kinfoKey = key
			a.kinfoInfo = info
			a.kinfoMu.Unlock()
		}
	}
	if kb := a.loadBackupMeta(); kb != nil {
		info.BackupVer = kb.Version
		info.BackupTime = kb.Time
	}
	if j := a.currentPendingKernelJournal(); j != nil {
		info.TransactionStatus = j.Phase
		info.TransactionError = j.Error
	}
	return info
}

func (a *App) handleKernelInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true, "kernel": a.currentKernelInfo()})
}

// handleKernelUpload 接收上传的内核（原始 ELF 或 .gz），校验后替换并重启。
func (a *App) handleKernelUpload(w http.ResponseWriter, r *http.Request) {
	target := a.kernelMaintenanceTarget()
	a.kernelMu.Lock()
	defer a.kernelMu.Unlock()
	lock, err := acquireKernelFileLock(a.kernelLockPath())
	if err != nil {
		if errors.Is(err, errKernelUpdateBusy) {
			writeErr(w, 409, err.Error())
		} else {
			writeErr(w, 500, err.Error())
		}
		return
	}
	defer lock.release()
	if _, err := a.recoverPendingKernelTransactionsLocked(a.kernelRuntimeOps()); err != nil {
		writeErr(w, 503, "未决内核事务恢复失败："+err.Error())
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxKernelUpload+8<<20)
	if err := r.ParseMultipartForm(maxKernelUpload); err != nil {
		writeErr(w, 400, "上传失败：文件过大或表单不合法（上限 96MB）")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, 400, "没有收到文件字段 file")
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxKernelUpload))
	if err != nil {
		writeErr(w, 400, "读取上传内容失败："+err.Error())
		return
	}
	if len(raw) == 0 {
		writeErr(w, 400, "上传的文件是空的")
		return
	}

	payload, wasGz, err := maybeGunzip(raw)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	res, herr := a.installKernelPayloadLocked(payload, nil, kernelExpectation{}, hdr.Filename, target, a.kernelInstallHooksOverride)
	if herr != nil {
		writeErr(w, herr.code, herr.msg)
		return
	}
	a.addLog("info", fmt.Sprintf("内核已更新：%s（上传文件 %s，%s）", res.Version, hdr.Filename,
		map[bool]string{true: "已解压 gzip", false: "原始 ELF"}[wasGz]))
	writeJSON(w, 200, map[string]any{
		"ok":              res.OK,
		"message":         res.Message,
		"version":         res.Version,
		"kernelSha256":    res.KernelSHA256,
		"buildInfoSha256": res.BuildInfoSHA256,
		"restarted":       res.Restarted,
		"rolledBack":      res.RolledBack,
		"error":           res.Error,
		"kernel":          a.currentKernelInfo(),
	})
}

// installResult 是一次内核安装的结果（上传与在线更新共用）。
type installResult struct {
	OK              bool
	Message         string
	Version         string
	KernelSHA256    string
	BuildInfoSHA256 string
	Restarted       bool
	RolledBack      bool
	Error           string
}

type installError struct {
	code int
	msg  string
}

// installKernelBytes 是手动上传路径：上传不带可信 buildinfo 时，成功提交会删除
// 旧 buildinfo，避免留下与新内核不匹配的旧元数据。
func (a *App) installKernelBytes(payload []byte, label string, target *engineTicket) (*installResult, *installError) {
	return a.installKernelPayload(payload, nil, kernelExpectation{}, label, target, kernelInstallHooks{})
}

// installKernelBundle 只用于固定在线资产，要求 kernel 与 buildinfo 一起验证和提交。
func (a *App) installKernelBundle(payload, buildInfo []byte, expect kernelExpectation, label string, target *engineTicket) (*installResult, *installError) {
	return a.installKernelPayload(payload, buildInfo, expect, label, target, kernelInstallHooks{})
}

func (a *App) installKernelPayload(payload, buildInfo []byte, expect kernelExpectation, label string, target *engineTicket, hooks kernelInstallHooks) (*installResult, *installError) {
	lock, err := acquireKernelFileLock(a.kernelLockPath())
	if err != nil {
		if errors.Is(err, errKernelUpdateBusy) {
			return nil, &installError{409, err.Error()}
		}
		return nil, &installError{500, err.Error()}
	}
	defer lock.release()
	runtime := a.kernelRuntimeOps()
	if _, err := a.recoverPendingKernelTransactionsLocked(runtime); err != nil {
		return nil, &installError{503, "未决内核事务恢复失败：" + err.Error()}
	}
	return a.installKernelPayloadLocked(payload, buildInfo, expect, label, target, hooks)
}

func (a *App) installKernelPayloadLocked(payload, buildInfo []byte, expect kernelExpectation, label string, target *engineTicket, hooks kernelInstallHooks) (*installResult, *installError) {
	runtime := a.kernelRuntimeOps()
	tx, ierr := a.commitKernelBundle(payload, buildInfo, expect, target != nil, hooks)
	if ierr != nil {
		return nil, ierr
	}
	if tx.Backup != nil {
		a.addLog("info", fmt.Sprintf("已备份旧内核：%s", tx.Backup.Version))
	}
	res := &installResult{
		OK: true, Version: tx.State.Version, KernelSHA256: tx.State.KernelSHA256,
		BuildInfoSHA256: tx.State.BuildInfoSHA256,
	}
	candidateErr := error(nil)
	action := actionSkipped
	if target != nil {
		var observedVersion string
		action, _, observedVersion, candidateErr = runtime.RestartAndVerify(target)
		candidateErr = verifyCandidateStart(action, observedVersion, candidateErr, tx.State.Version)
	}
	if candidateErr != nil {
		a.addLog("error", "新内核启动失败，自动回滚："+candidateErr.Error())
		rollbackErr := a.rollbackAndRestartKernelJournal(tx.Journal, runtime)
		if tx.Backup != nil {
			res.KernelSHA256 = tx.Backup.KernelSHA256
			res.BuildInfoSHA256 = tx.Backup.BuildInfoSHA256
		} else {
			res.KernelSHA256 = ""
			res.BuildInfoSHA256 = ""
		}
		res.OK = false
		res.RolledBack = true
		if rollbackErr != nil {
			res.Error = "候选启动失败，回滚后旧内核仍不可用（failed）：" + rollbackErr.Error()
			res.Message = "更新失败，旧内核恢复也失败"
			res.OK = false
		} else {
			res.Error = "新内核已通过校验，但启动失败，已恢复并重新启动旧 kernel+buildinfo：" + candidateErr.Error()
			res.Message = "启动失败，已回滚并恢复旧内核"
		}
		return res, nil
	}
	if target != nil && action == actionCompleted {
		if err := a.completeKernelJournal(tx.Journal); err != nil {
			a.addLog("error", "完成内核目标 journal 失败："+err.Error())
			res.Error = err.Error()
			res.OK = false
			res.Message = "新内核已启动，但事务落盘失败"
			return res, nil
		}
		a.pruneKernelBackups()
		res.Restarted = true
		res.Message = "内核已更新并重启"
		_ = label
		return res, nil
	}
	if err := a.completeKernelJournal(tx.Journal); err != nil {
		return nil, &installError{500, "完成内核事务失败：" + err.Error()}
	}
	a.pruneKernelBackups()
	res.Message = "内核已更新"
	_ = label
	return res, nil
}

// appReloadDryRun 用指定内核跑一次 `-t` 配置校验。
func (a *App) appReloadDryRun(kernel string) error {
	cfgPath := a.configPath()
	if err := a.WriteConfig(); err != nil {
		// 典型情况：刚装好还没加订阅，生成不出完整配置。
		// 这时不该拦着不让换内核 —— 用一份最小配置验证「这个内核能跑、认得基本结构」即可。
		a.addLog("info", "暂无可用于校验的配置（"+err.Error()+"），改用最小配置校验新内核")
		_ = os.MkdirAll(a.kernelDir(), 0o755)
		minimal := filepath.Join(a.kernelDir(), "dryrun-minimal.yaml")
		if werr := os.WriteFile(minimal, []byte("mixed-port: 7890\nmode: rule\nlog-level: info\n"), 0o600); werr != nil {
			return fmt.Errorf("无法写入临时校验配置：%v", werr)
		}
		defer func() { _ = os.Remove(minimal) }()
		cfgPath = minimal
	}
	out, err := run(90*time.Second, kernel, "-t", "-d", a.dataDir, "-f", cfgPath)
	if err != nil {
		return fmt.Errorf("%s", tail(out, 500))
	}
	return nil
}

// backupCurrentKernel 把当前 kernel/buildinfo 成对复制到数据目录并记下元信息。
func (a *App) backupCurrentKernel() (*kernelBackup, error) {
	if !fileExists(a.mihomoPath) {
		return nil, nil
	}
	if err := os.MkdirAll(a.kernelDir(), 0o755); err != nil {
		return nil, err
	}
	stamp := time.Now().UnixNano()
	dst := filepath.Join(a.kernelDir(), fmt.Sprintf("mihomo.backup-%d", stamp))
	if err := copyFile(a.mihomoPath, dst); err != nil {
		return nil, err
	}
	_ = os.Chmod(dst, 0o755)
	ver, _ := a.readKernelVersion(a.mihomoPath)
	kernelSHA := sha256File(dst)
	if kernelSHA == "" || kernelSHA != sha256File(a.mihomoPath) {
		_ = os.Remove(dst)
		return nil, fmt.Errorf("旧 kernel 备份摘要复验失败")
	}
	kb := &kernelBackup{Path: dst, KernelSHA256: kernelSHA, Version: ver, Time: time.Now().Unix()}
	if fileExists(a.kernelBuildInfoPath()) {
		infoDst := fmt.Sprintf("%s.buildinfo", dst)
		if err := copyFile(a.kernelBuildInfoPath(), infoDst); err != nil {
			_ = os.Remove(dst)
			return nil, err
		}
		infoSHA := sha256File(infoDst)
		if infoSHA == "" || infoSHA != sha256File(a.kernelBuildInfoPath()) {
			_ = os.Remove(dst)
			_ = os.Remove(infoDst)
			return nil, fmt.Errorf("旧 buildinfo 备份摘要复验失败")
		}
		kb.BuildInfoPath = infoDst
		kb.BuildInfoSHA256 = infoSHA
	}
	if fileExists(a.kernelRecordPath()) {
		recordDst := fmt.Sprintf("%s.sha256", dst)
		if err := copyFile(a.kernelRecordPath(), recordDst); err != nil {
			_ = os.Remove(dst)
			if kb.BuildInfoPath != "" {
				_ = os.Remove(kb.BuildInfoPath)
			}
			return nil, err
		}
		recordSHA := sha256File(recordDst)
		if recordSHA == "" || recordSHA != sha256File(a.kernelRecordPath()) {
			_ = os.Remove(dst)
			if kb.BuildInfoPath != "" {
				_ = os.Remove(kb.BuildInfoPath)
			}
			_ = os.Remove(recordDst)
			return nil, fmt.Errorf("旧 SHA 记录备份摘要复验失败")
		}
		kb.RecordPath = recordDst
		kb.RecordSHA256 = recordSHA
	}
	a.saveBackupMeta(kb)
	return kb, nil
}

// pruneKernelBackups 只在事务成功后清理，失败回滚期间保留旧 meta 指向的备份。
func (a *App) pruneKernelBackups() {
	kb := a.loadBackupMeta()
	if kb == nil {
		return
	}
	if entries, err := os.ReadDir(a.kernelDir()); err == nil {
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "mihomo.backup-") {
				continue
			}
			path := filepath.Join(a.kernelDir(), e.Name())
			if path != kb.Path && path != kb.BuildInfoPath && path != kb.RecordPath {
				_ = os.Remove(path)
			}
		}
	}
}

func (a *App) handleKernelRollback(w http.ResponseWriter, r *http.Request) {
	target := a.kernelMaintenanceTarget()
	a.kernelMu.Lock()
	defer a.kernelMu.Unlock()
	lock, err := acquireKernelFileLock(a.kernelLockPath())
	if err != nil {
		if errors.Is(err, errKernelUpdateBusy) {
			writeErr(w, 409, err.Error())
		} else {
			writeErr(w, 500, err.Error())
		}
		return
	}
	defer lock.release()
	runtime := a.kernelRuntimeOps()
	if _, err := a.recoverPendingKernelTransactionsLocked(runtime); err != nil {
		writeErr(w, 503, "未决内核事务恢复失败："+err.Error())
		return
	}

	kb := a.loadBackupMeta()
	if kb == nil {
		writeErr(w, 400, "没有可回滚的备份")
		return
	}
	kernel, err := os.ReadFile(kb.Path)
	if err != nil || sha256Bytes(kernel) != kb.KernelSHA256 {
		writeErr(w, 500, "旧 kernel 备份损坏或摘要不符")
		return
	}
	var info []byte
	if kb.BuildInfoPath != "" {
		info, err = os.ReadFile(kb.BuildInfoPath)
		if err != nil || sha256Bytes(info) != kb.BuildInfoSHA256 {
			writeErr(w, 500, "旧 buildinfo 备份损坏或摘要不符")
			return
		}
	}
	tx, ierr := a.commitKernelBundle(kernel, info, kernelExpectation{}, target != nil, a.kernelInstallHooksOverride)
	if ierr != nil {
		writeErr(w, ierr.code, ierr.msg)
		return
	}

	result := actionSkipped
	restartErr := error(nil)
	if target != nil {
		var observedVersion string
		result, _, observedVersion, restartErr = runtime.RestartAndVerify(target)
		restartErr = verifyCandidateStart(result, observedVersion, restartErr, tx.State.Version)
	}
	if restartErr != nil {
		restoreErr := a.rollbackAndRestartKernelJournal(tx.Journal, runtime)
		if restoreErr != nil {
			writeErr(w, 500, "回滚后内核启动失败："+restartErr.Error()+"；恢复原组合也失败："+restoreErr.Error())
		} else {
			writeErr(w, 500, "回滚后内核启动失败，已恢复并重新启动原组合："+restartErr.Error())
		}
		return
	}
	if err := a.completeKernelJournal(tx.Journal); err != nil {
		writeErr(w, 500, "回滚已启动但完成事务失败："+err.Error())
		return
	}
	a.pruneKernelBackups()
	a.addLog("info", "内核已回滚："+kb.Version)
	writeJSON(w, 200, map[string]any{
		"ok":        true,
		"message":   "已回滚到 " + kb.Version,
		"restarted": result == actionCompleted,
		"kernel":    a.currentKernelInfo(),
	})
}

// replaceFile 优先用 rename；跨文件系统时退回复制。
func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	return nil
}

var _ = json.Marshal
