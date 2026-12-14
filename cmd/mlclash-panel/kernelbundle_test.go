package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func bundleTestKernel(version string) []byte {
	return []byte(fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n-v) echo 'Mihomo Meta %s linux arm (stub)' ;;\n-t) exit 0 ;;\n*) exit 0 ;;\nesac\n", version))
}

func bundleTestBuildInfo() []byte {
	return []byte(`go_version=go1.26.12
	build	-tags=with_low_memory,no_fake_tcp,no_tailscale,no_easytier,no_zerotier
	build	CGO_ENABLED=0
	build	GOOS=linux
	build	GOARCH=arm
	build	GOARM=7
	build	vcs=git
	build	vcs.revision=af0c8cd6fe314e01cad8bb6bfbe3df717262a1a0
	build	vcs.modified=false
`)
}

func newBundleTestApp(t *testing.T) *App {
	t.Helper()
	t.Setenv("MLCLASH_TEST_KERNEL", "1")
	root := t.TempDir()
	a := &App{dataDir: filepath.Join(root, "data"), mihomoPath: filepath.Join(root, "bin", "mihomo")}
	a.settings = defaultSettings()
	a.settings.RedirPort = freePort(t)
	a.settings.MixedPort = freePort(t)
	a.settings.APIPort = freePort(t)
	a.settings.LanIf = "br0"
	a.settings.ClashSecret = "test-secret"
	a.engine = NewEngine(a)
	a.logRing = newRingBuffer(100)
	_ = os.MkdirAll(filepath.Join(a.dataDir, "providers"), 0o755)
	_ = os.MkdirAll(filepath.Join(a.dataDir, "rules"), 0o755)
	_ = os.MkdirAll(filepath.Dir(a.mihomoPath), 0o755)
	return a
}

func installBundleTestFiles(t *testing.T, a *App, kernel, info []byte) {
	t.Helper()
	if err := os.WriteFile(a.mihomoPath, kernel, 0o755); err != nil {
		t.Fatal(err)
	}
	if info != nil {
		if err := os.WriteFile(a.kernelBuildInfoPath(), info, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	record := kernelRecordBytes(sha256Bytes(kernel), sha256Bytes(info))
	if err := os.WriteFile(a.kernelRecordPath(), record, 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertBundleTestFiles(t *testing.T, a *App, kernel, info []byte) {
	t.Helper()
	gotKernel, err := os.ReadFile(a.mihomoPath)
	if err != nil || !bytes.Equal(gotKernel, kernel) {
		t.Fatalf("kernel 未恢复：%v", err)
	}
	gotInfo, err := os.ReadFile(a.kernelBuildInfoPath())
	if err != nil || !bytes.Equal(gotInfo, info) {
		t.Fatalf("buildinfo 未与 kernel 一起恢复：%v", err)
	}
	wantRecord := kernelRecordBytes(sha256Bytes(kernel), sha256Bytes(info))
	gotRecord, err := os.ReadFile(a.kernelRecordPath())
	if err != nil || !bytes.Equal(gotRecord, wantRecord) {
		t.Fatalf("实际 SHA 记录未恢复：%v", err)
	}
}

func bundleExpectation(kernel, info []byte) kernelExpectation {
	return kernelExpectation{
		KernelSHA256: sha256Bytes(kernel), KernelSize: int64(len(kernel)),
		BuildInfoSHA256: sha256Bytes(info), BuildInfoSize: int64(len(info)),
	}
}

func TestCommitKernelBundleRollsBackPair(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)

	t.Run("提交 buildinfo 前失败", func(t *testing.T) {
		_, ierr := a.commitKernelBundle(newKernel, info, bundleExpectation(newKernel, info), false, kernelInstallHooks{
			BetweenRenames: func() error { return fmt.Errorf("注入半提交失败") },
		})
		if ierr == nil {
			t.Fatal("半提交失败应返回错误")
		}
		assertBundleTestFiles(t, a, oldKernel, info)
	})

	t.Run("最终复验后失败", func(t *testing.T) {
		_, ierr := a.commitKernelBundle(newKernel, info, bundleExpectation(newKernel, info), false, kernelInstallHooks{
			AfterFinalVerify: func() error { return fmt.Errorf("注入最终复验失败") },
		})
		if ierr == nil {
			t.Fatal("最终复验失败应返回错误")
		}
		assertBundleTestFiles(t, a, oldKernel, info)
	})

	t.Run("启动失败回滚", func(t *testing.T) {
		tx, ierr := a.commitKernelBundle(newKernel, info, bundleExpectation(newKernel, info), false, kernelInstallHooks{})
		if ierr != nil {
			t.Fatalf("新组合提交失败：%v", ierr)
		}
		if err := a.restoreKernelBackup(tx.Backup); err != nil {
			t.Fatalf("恢复旧组合失败：%v", err)
		}
		a.saveBackupMeta(tx.PreviousMeta)
		assertBundleTestFiles(t, a, oldKernel, info)
	})
}

func TestCommitKernelBundleRejectsValidation(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	newKernel := bundleTestKernel("v1.19.35")
	tampered := append([]byte(nil), info...)
	tampered[len(tampered)-1] ^= 1
	expect := bundleExpectation(newKernel, info)
	if _, ierr := a.commitKernelBundle(newKernel, tampered, expect, false, kernelInstallHooks{}); ierr == nil {
		t.Fatal("被篡改的 buildinfo 应被拒绝")
	}
	assertBundleTestFiles(t, a, oldKernel, info)
}

func TestDownloadKernelBundleFailures(t *testing.T) {
	oldMirrors := kernelMirrors
	kernelMirrors = nil
	defer func() { kernelMirrors = oldMirrors }()

	kernel := []byte("fixed-kernel-payload")
	info := bundleTestBuildInfo()
	expect := bundleExpectation(kernel, info)

	t.Run("kernel 下载失败", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "download failed", http.StatusBadGateway)
		}))
		defer srv.Close()
		a := &App{}
		a.engine = NewEngine(a)
		if _, _, _, err := a.downloadVerifiedKernelUpdateExpectation(srv.URL+"/k", srv.URL+"/i", expect, nil); err == nil {
			t.Fatal("下载失败应返回错误")
		}
	})

	t.Run("buildinfo 下载失败", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/k" {
				_, _ = w.Write(kernel)
				return
			}
			http.Error(w, "missing info", http.StatusNotFound)
		}))
		defer srv.Close()
		a := &App{}
		a.engine = NewEngine(a)
		if _, _, _, err := a.downloadVerifiedKernelUpdateExpectation(srv.URL+"/k", srv.URL+"/i", expect, nil); err == nil {
			t.Fatal("buildinfo 下载失败应返回错误")
		}
	})

	t.Run("摘要验证失败", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/k" {
				_, _ = w.Write([]byte("tampered-kernel-payload"))
				return
			}
			_, _ = w.Write(info)
		}))
		defer srv.Close()
		a := &App{}
		a.engine = NewEngine(a)
		if _, _, _, err := a.downloadVerifiedKernelUpdateExpectation(srv.URL+"/k", srv.URL+"/i", expect, nil); err == nil {
			t.Fatal("摘要验证失败应返回错误")
		}
	})
}

type fakeKernelRuntime struct {
	restartAction  engineAction
	restartTicket  engineTicket
	restartVersion string
	restartErr     error
	startAction    engineAction
	startVersion   string
	startErr       []error
	stopCalls      int
	restartCalls   int
	startCalls     int
}

func (f *fakeKernelRuntime) Stop() error {
	f.stopCalls++
	return nil
}

func (f *fakeKernelRuntime) RestartAndVerify(*engineTicket) (engineAction, engineTicket, string, error) {
	f.restartCalls++
	return f.restartAction, f.restartTicket, f.restartVersion, f.restartErr
}

func (f *fakeKernelRuntime) StartAndVerify() (engineAction, string, error) {
	f.startCalls++
	if len(f.startErr) == 0 {
		return f.startAction, f.startVersion, nil
	}
	err := f.startErr[0]
	f.startErr = f.startErr[1:]
	return actionFailed, "", err
}

func activeBundleJournals(t *testing.T, a *App) []*kernelJournal {
	t.Helper()
	entries, err := os.ReadDir(a.kernelTransactionRoot())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []*kernelJournal
	for _, e := range entries {
		if !e.IsDir() || len(e.Name()) < 4 || e.Name()[:4] != "txn-" {
			continue
		}
		j, err := readKernelJournal(filepath.Join(a.kernelTransactionRoot(), e.Name()))
		if err == nil {
			out = append(out, j)
		}
	}
	return out
}

func TestKernelCandidateFailureRestartsOld(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	runtime := &fakeKernelRuntime{
		restartAction: actionFailed, restartErr: fmt.Errorf("候选启动失败"),
		startAction: actionCompleted, startVersion: "v1.19.33",
	}
	a.kernelRuntimeOverride = runtime
	target := engineTicket{}
	res, ierr := a.installKernelPayload(newKernel, info, bundleExpectation(newKernel, info), "test", &target, kernelInstallHooks{})
	if ierr != nil {
		t.Fatalf("安装入口返回内部错误：%v", ierr)
	}
	if res.OK || !res.RolledBack {
		t.Fatalf("候选失败应回滚：%+v", res)
	}
	if runtime.startCalls != 1 || runtime.stopCalls < 1 {
		t.Fatalf("回滚后必须停止并重新启动旧核：start=%d stop=%d", runtime.startCalls, runtime.stopCalls)
	}
	assertBundleTestFiles(t, a, oldKernel, info)
	if pending := activeBundleJournals(t, a); len(pending) != 0 {
		t.Fatalf("回滚成功后仍有未决 journal：%+v", pending)
	}
}

func TestKernelRollbackOldStartFailureMarksFailedAndRetries(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	fail := fmt.Errorf("旧核控制 API 不可达")
	runtime := &fakeKernelRuntime{
		restartAction: actionFailed, restartErr: fmt.Errorf("候选启动失败"),
		startAction: actionFailed,
		startErr:    []error{fail, fail},
	}
	a.kernelRuntimeOverride = runtime
	target := engineTicket{}
	res, ierr := a.installKernelPayload(newKernel, info, bundleExpectation(newKernel, info), "test", &target, kernelInstallHooks{})
	if ierr != nil {
		t.Fatalf("安装入口返回内部错误：%v", ierr)
	}
	if res.OK || !res.RolledBack || res.Message != "更新失败，旧内核恢复也失败" {
		t.Fatalf("旧核恢复失败状态不清楚：%+v", res)
	}
	if runtime.startCalls != 2 {
		t.Fatalf("旧核失败后应再次恢复并重试一次启动，实际 start=%d", runtime.startCalls)
	}
	assertBundleTestFiles(t, a, oldKernel, info)
	pending := activeBundleJournals(t, a)
	if len(pending) != 1 || pending[0].Phase != kernelJournalRollbackFailed || pending[0].Error == "" {
		t.Fatalf("必须持久保留 failed journal：%+v", pending)
	}
	if infoNow := a.currentKernelInfo(); infoNow.TransactionStatus != kernelJournalRollbackFailed {
		t.Fatalf("状态接口未暴露 failed：%+v", infoNow)
	}
}

func TestKernelInterruptedCommitRecoveryIsIdempotent(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	_, ierr := a.commitKernelBundle(newKernel, info, bundleExpectation(newKernel, info), true, kernelInstallHooks{
		BetweenRenames:             func() error { return fmt.Errorf("掉电模拟") },
		LeavePendingBetweenRenames: true,
	})
	if ierr == nil {
		t.Fatal("模拟中断应返回未决错误")
	}
	gotKernel, _ := os.ReadFile(a.mihomoPath)
	if bytes.Equal(gotKernel, oldKernel) {
		t.Fatal("模拟中断后目的 kernel 应是未完整提交的新文件")
	}
	pending := activeBundleJournals(t, a)
	if len(pending) != 1 || pending[0].Phase != kernelJournalCommitting ||
		pending[0].Old.KernelSHA256 != sha256Bytes(oldKernel) ||
		pending[0].New.KernelSHA256 != sha256Bytes(newKernel) {
		t.Fatalf("journal 未持久记录旧/新摘要：%+v", pending)
	}

	runtime := &fakeKernelRuntime{startAction: actionCompleted, startVersion: "v1.19.33"}
	recovered, err := a.recoverPendingKernelTransactionsLocked(runtime)
	if err != nil || !recovered {
		t.Fatalf("首次恢复失败：recovered=%v err=%v", recovered, err)
	}
	assertBundleTestFiles(t, a, oldKernel, info)
	if runtime.startCalls != 1 {
		t.Fatalf("恢复旧组合后必须重启并验证旧核，实际 start=%d", runtime.startCalls)
	}

	recovered, err = a.recoverPendingKernelTransactionsLocked(runtime)
	if err != nil || recovered {
		t.Fatalf("重复恢复应幂等无操作：recovered=%v err=%v", recovered, err)
	}
	if runtime.startCalls != 1 {
		t.Fatalf("重复恢复不应再次启动：start=%d", runtime.startCalls)
	}
}

func TestKernelUpdateEntryRecoversPendingBeforeNextUpdate(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	_, ierr := a.commitKernelBundle(newKernel, info, bundleExpectation(newKernel, info), true, kernelInstallHooks{
		BetweenRenames:             func() error { return fmt.Errorf("掉电模拟") },
		LeavePendingBetweenRenames: true,
	})
	if ierr == nil {
		t.Fatal("模拟中断应保持未决")
	}
	runtime := &fakeKernelRuntime{
		startAction: actionCompleted, startVersion: "v1.19.33",
		restartAction: actionCompleted, restartVersion: "v1.19.35",
	}
	a.kernelRuntimeOverride = runtime
	target := engineTicket{}
	res, ierr := a.installKernelPayload(newKernel, info, bundleExpectation(newKernel, info), "next", &target, kernelInstallHooks{})
	if ierr != nil || res == nil || !res.OK {
		t.Fatalf("下一次更新前未完成恢复：res=%+v err=%v", res, ierr)
	}
	if runtime.startCalls != 1 || runtime.restartCalls != 1 {
		t.Fatalf("应先恢复并重启旧核，再启动候选：start=%d restart=%d", runtime.startCalls, runtime.restartCalls)
	}
	if got, _ := os.ReadFile(a.mihomoPath); !bytes.Equal(got, newKernel) {
		t.Fatal("恢复后下一次更新未提交新候选")
	}
	if pending := activeBundleJournals(t, a); len(pending) != 0 {
		t.Fatalf("事务完成后仍残留 journal：%+v", pending)
	}
}

func TestKernelFileLockRejectsConcurrentOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kernel.lock")
	first, err := acquireKernelFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.release()
	if second, err := acquireKernelFileLock(path); err == nil {
		second.release()
		t.Fatal("第二个事务持有者不应取得锁")
	} else if err != errKernelUpdateBusy {
		t.Fatalf("并发锁错误不对：%v", err)
	}
}

func uploadKernelThroughHandler(t *testing.T, a *App, kernel []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "mihomo-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(kernel); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/kernel/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	a.handleKernelUpload(rec, req)
	return rec
}

func decodeUploadResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析 handler 响应失败：%v body=%s", err, rec.Body.String())
	}
	return got
}

func TestKernelUploadHandlerRejectsUnverifiedCandidateStarts(t *testing.T) {
	cases := []struct {
		name           string
		restartAction  engineAction
		restartVersion string
		restartErr     error
	}{
		{name: "skipped nil", restartAction: actionSkipped, restartVersion: "v1.19.35"},
		{name: "start error", restartAction: actionFailed, restartVersion: "v1.19.35", restartErr: fmt.Errorf("exec failed")},
		{name: "completed with error", restartAction: actionCompleted, restartVersion: "v1.19.35", restartErr: fmt.Errorf("late probe error")},
		{name: "wrong version", restartAction: actionCompleted, restartVersion: "v1.19.34"},
		{name: "empty version", restartAction: actionCompleted, restartVersion: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newBundleTestApp(t)
			oldKernel := bundleTestKernel("v1.19.33")
			newKernel := bundleTestKernel("v1.19.35")
			info := bundleTestBuildInfo()
			installBundleTestFiles(t, a, oldKernel, info)
			runtime := &fakeKernelRuntime{
				restartAction: tc.restartAction, restartVersion: tc.restartVersion, restartErr: tc.restartErr,
				startAction: actionCompleted, startVersion: "v1.19.33",
			}
			a.kernelRuntimeOverride = runtime
			a.kernelTargetOverride = &engineTicket{}
			rec := uploadKernelThroughHandler(t, a, newKernel)
			got := decodeUploadResponse(t, rec)
			if rec.Code != http.StatusOK || got["ok"] != false || got["rolledBack"] != true {
				t.Fatalf("候选启动未确认时 handler 不应成功：code=%d body=%s", rec.Code, rec.Body.String())
			}
			if runtime.startCalls != 1 {
				t.Fatalf("失败候选之后必须重启并验证旧核一次，实际=%d", runtime.startCalls)
			}
			assertBundleTestFiles(t, a, oldKernel, info)
		})
	}
}

func TestKernelUploadHandlerOldRollbackSkippedKeepsFailedState(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	runtime := &fakeKernelRuntime{
		restartAction: actionSkipped, restartVersion: "v1.19.35",
		startAction: actionSkipped, startVersion: "v1.19.33",
	}
	a.kernelRuntimeOverride = runtime
	a.kernelTargetOverride = &engineTicket{}
	rec := uploadKernelThroughHandler(t, a, newKernel)
	got := decodeUploadResponse(t, rec)
	if got["ok"] != false || got["message"] != "更新失败，旧内核恢复也失败" {
		t.Fatalf("旧核 skipped 必须保留失败状态：%s", rec.Body.String())
	}
	if runtime.startCalls != 2 {
		t.Fatalf("旧核启动 skipped 应再次恢复并重试，实际=%d", runtime.startCalls)
	}
	pending := activeBundleJournals(t, a)
	if len(pending) != 1 || pending[0].Phase != kernelJournalRollbackFailed {
		t.Fatalf("旧核 skipped 后未保留 rollback_failed：%+v", pending)
	}
	assertBundleTestFiles(t, a, oldKernel, info)
}

func TestKernelUploadHandlerRestoreFailurePreservesEvidence(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	a.kernelTargetOverride = &engineTicket{}
	destDir := filepath.Dir(a.mihomoPath)
	a.kernelInstallHooksOverride = kernelInstallHooks{
		BetweenRenames: func() error {
			if err := os.Chmod(destDir, 0o500); err != nil {
				return err
			}
			return fmt.Errorf("注入同步提交失败且目的目录不可恢复")
		},
	}
	rec := uploadKernelThroughHandler(t, a, newKernel)
	_ = os.Chmod(destDir, 0o755)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("恢复失败必须返回明确 500：%d %s", rec.Code, rec.Body.String())
	}
	pending := activeBundleJournals(t, a)
	if len(pending) != 1 || pending[0].Phase != kernelJournalRollbackFailed || pending[0].Error == "" {
		t.Fatalf("恢复失败必须保留 rollback_failed journal：%+v", pending)
	}
	j := pending[0]
	for label, path := range map[string]string{
		"旧 kernel 备份": j.Old.Path, "旧 buildinfo 备份": j.Old.BuildInfoPath,
		"SHA stage": j.StageRecord,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s 未保留：%s err=%v", label, path, err)
		}
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("rollback_failed")) {
		t.Fatalf("handler 未明确报告 rollback_failed：%s", rec.Body.String())
	}
	// 面板不能继续；目录恢复权限后由下一次入口恢复同一旧组合。
	runtime := &fakeKernelRuntime{startAction: actionCompleted, startVersion: "v1.19.33"}
	a.kernelRuntimeOverride = runtime
	recovered, err := a.recoverPendingKernelTransactionsLocked(runtime)
	if err != nil || !recovered {
		t.Fatalf("恢复入口未能处理保留证据：%v", err)
	}
	assertBundleTestFiles(t, a, oldKernel, info)
}

func TestKernelRecoveryFailureKeepsAllRemainingStagesInWritableDir(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	a.kernelRuntimeOverride = &fakeKernelRuntime{startAction: actionCompleted, startVersion: "v1.19.33"}
	target := engineTicket{}
	hooks := kernelInstallHooks{
		BetweenRenames: func() error {
			pending := activeBundleJournals(t, a)
			if len(pending) != 1 {
				t.Fatalf("提交阶段应有唯一 journal：%+v", pending)
			}
			// 目的目录保持可写；通过篡改持久旧备份使恢复校验失败，原路径仍保留证据。
			if err := os.WriteFile(pending[0].Old.Path, append(oldKernel, []byte("tamper")...), 0o755); err != nil {
				return err
			}
			return fmt.Errorf("注入恢复校验失败")
		},
	}
	_, ierr := a.installKernelPayload(newKernel, info, bundleExpectation(newKernel, info), "writable-test", &target, hooks)
	if ierr == nil || !bytes.Contains([]byte(ierr.msg), []byte("rollback_failed")) {
		t.Fatalf("可写目录恢复失败应返回明确 rollback_failed：%v", ierr)
	}
	if mode, err := os.Stat(filepath.Dir(a.mihomoPath)); err != nil || mode.Mode().Perm()&0o200 == 0 {
		t.Fatalf("负向测试目录应保持可写：mode=%v err=%v", mode, err)
	}
	pending := activeBundleJournals(t, a)
	if len(pending) != 1 || pending[0].Phase != kernelJournalRollbackFailed {
		t.Fatalf("可写目录恢复失败必须保留 rollback_failed journal：%+v", pending)
	}
	j := pending[0]
	for label, path := range map[string]string{
		"旧 kernel 备份": j.Old.Path, "旧 buildinfo 备份": j.Old.BuildInfoPath,
		"旧 SHA 备份": j.Old.RecordPath, "buildinfo stage": j.StageBuildInfo,
		"SHA stage": j.StageRecord, "journal": filepath.Join(j.Dir, "journal.json"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s 未保留：%s err=%v", label, path, err)
		}
	}
}

func TestRestoreNilRemovesKernelCompanionFiles(t *testing.T) {
	a := newBundleTestApp(t)
	if err := os.MkdirAll(filepath.Dir(a.mihomoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		a.mihomoPath, a.kernelBuildInfoPath(), a.kernelRecordPath(), a.installedStatePath(),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("first-install-artifact"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.restoreKernelBackup(nil); err != nil {
		t.Fatalf("无旧核首次安装回滚应成功清理：%v", err)
	}
	for _, path := range []string{
		a.mihomoPath, a.kernelBuildInfoPath(), a.kernelRecordPath(), a.installedStatePath(),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("首次安装回滚后仍有残留：%s err=%v", path, err)
		}
	}
}

func TestFirstInstallRestoreResidualKeepsJournalAndStage(t *testing.T) {
	a := newBundleTestApp(t)
	firstKernel := bundleTestKernel("v1.19.35")
	// 没有旧 kernel；制造一个删除阶段无法移除的非空 buildinfo 目录残留。
	if err := os.MkdirAll(filepath.Dir(a.kernelBuildInfoPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.kernelBuildInfoPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	residualChild := filepath.Join(a.kernelBuildInfoPath(), "residual")
	if err := os.WriteFile(residualChild, []byte("must-stay"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.kernelRuntimeOverride = &fakeKernelRuntime{}
	target := engineTicket{}
	_, ierr := a.installKernelPayload(firstKernel, nil, kernelExpectation{}, "first-install", &target, kernelInstallHooks{})
	if ierr == nil || !bytes.Contains([]byte(ierr.msg), []byte("rollback_failed")) {
		t.Fatalf("首次安装删除残留应返回 rollback_failed：%v", ierr)
	}
	pending := activeBundleJournals(t, a)
	if len(pending) != 1 || pending[0].Phase != kernelJournalRollbackFailed {
		t.Fatalf("首次安装恢复失败必须保留 journal：%+v", pending)
	}
	j := pending[0]
	if j.HasOldKernel {
		t.Fatal("此用例应为无旧核分支")
	}
	for label, path := range map[string]string{
		"SHA stage": j.StageRecord, "journal": filepath.Join(j.Dir, "journal.json"),
		"删除失败残留": residualChild,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s 未保留：%s err=%v", label, path, err)
		}
	}
	if _, err := os.Stat(a.mihomoPath); !os.IsNotExist(err) {
		t.Fatalf("恢复已成功删除的 kernel 不应被误报为残留：%v", err)
	}
}

func TestKernelUploadHandlerSyncRestoreCleansJournal(t *testing.T) {
	a := newBundleTestApp(t)
	oldKernel := bundleTestKernel("v1.19.33")
	newKernel := bundleTestKernel("v1.19.35")
	info := bundleTestBuildInfo()
	installBundleTestFiles(t, a, oldKernel, info)
	a.kernelTargetOverride = &engineTicket{}
	a.kernelInstallHooksOverride = kernelInstallHooks{
		BetweenRenames: func() error { return fmt.Errorf("注入同步半提交失败") },
	}
	rec := uploadKernelThroughHandler(t, a, newKernel)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("半提交失败应返回 500：%d %s", rec.Code, rec.Body.String())
	}
	if pending := activeBundleJournals(t, a); len(pending) != 0 {
		t.Fatalf("旧组合恢复并验证后不应残留 journal：%+v", pending)
	}
	assertBundleTestFiles(t, a, oldKernel, info)
}

func TestKernelVersionNormalizationExact(t *testing.T) {
	valid := []struct {
		expected, actual string
	}{
		{"Mihomo Meta v1.19.35 linux arm with go1.26.12", "v1.19.35"},
		{"v1.19.35", "1.19.35"},
		{"Mihomo Meta V1.19.35 (linux/arm)", "V1.19.35"},
	}
	for _, c := range valid {
		if !kernelVersionsEqual(c.expected, c.actual) {
			t.Errorf("应精确相等：%q vs %q", c.expected, c.actual)
		}
	}
	invalid := [][2]string{
		{"Mihomo Meta v1.19.35 linux", "v1.19.350"},
		{"Mihomo Meta v1.19.35 linux", "xv1.19.35"},
		{"Mihomo Meta v1.19.35-rc1 linux", "v1.19.35"},
		{"Mihomo Meta v1.19.35 linux", ""},
		{"Mihomo Meta v1.19.35 linux", "not-a-version"},
		{"", "v1.19.35"},
	}
	for _, c := range invalid {
		if kernelVersionsEqual(c[0], c[1]) {
			t.Errorf("不应宽松判等：%q vs %q", c[0], c[1])
		}
	}
}
