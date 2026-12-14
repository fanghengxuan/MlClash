package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type workingCore struct {
	cmd  *exec.Cmd
	done chan struct{}
	// Wait 写入结果后关闭 done。只有持有 life 的当前代所有者清理规则。
	waitErr error
	ready   bool
	reaping bool
}

type engineTicket struct {
	gen, intent, stopSeq uint64
	duringStop           bool
}

type engineAction uint8

const (
	actionSkipped engineAction = iota
	actionSatisfied
	actionCompleted
	actionFailed
	actionInterrupted
)

type runSource uint8

const (
	runExplicit runSource = iota
	runBoot
	runRecovery
	runScheduled
	runMaintenance
)

type runRequest struct {
	ticket engineTicket
	source runSource
	plan   restartPlan
	// 一旦接管旧核，定时重启的后续步骤只受原运行意图和代际约束。
	restartStarted bool
}

var errEngineRevoked = errors.New("内核操作已取消，请重试")
var errCoreReaping = errors.New("尚未确认上一内核进程退出，请重试停止")

func (e *Engine) ticket() engineTicket {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ticketLocked()
}

func (e *Engine) ticketLocked() engineTicket {
	return engineTicket{e.gen, e.intent, e.stopSeq, e.stopping != 0}
}

func (e *Engine) admittedLocked(ticket engineTicket) bool {
	return e.stopping == 0 && !e.closing && e.ticketLocked() == ticket
}

func (e *Engine) runningLocked() bool {
	return e.running && (e.core == nil || !coreExited(e.core))
}

func coreExited(core *workingCore) bool {
	select {
	case <-core.done:
		return true
	default:
		return false
	}
}

func (e *Engine) readyLocked(ticket engineTicket) bool {
	return e.admittedLocked(ticket) && e.wanted && e.core != nil &&
		e.core.ready && !e.core.reaping && !coreExited(e.core)
}

func (e *Engine) ready(ticket engineTicket) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.readyLocked(ticket)
}

func (a *App) applyTicket() engineTicket {
	if a.engine == nil {
		return engineTicket{}
	}
	return a.engine.ticket()
}

func (a *App) appReload(ticket engineTicket) error {
	e := a.engine
	if e == nil {
		return nil
	}
	e.mu.Lock()
	canApply := e.admittedLocked(ticket) && e.core != nil && !e.core.reaping && !coreExited(e.core)
	e.mu.Unlock()
	if !canApply {
		return nil
	}
	_, err := e.reloadFor(ticket, false)
	return err
}

// lockRun 先读设置再取得 Engine.mu，在同一个准入点核对策略和运行意图。
// 返回时持有 Engine.mu，调用者负责释放。life 保留操作的所有权。
func (e *Engine) lockRun(req runRequest) bool {
	policyOK := true
	switch {
	case req.source == runBoot || req.source == runRecovery:
		e.app.mu.RLock()
		defer e.app.mu.RUnlock()
		policyOK = e.app.settings.AutoStart
	case req.source == runScheduled && !req.restartStarted:
		e.app.mu.RLock()
		defer e.app.mu.RUnlock()
		policyOK = req.plan.reason != "" && e.app.scheduledRestartDueLocked(req.plan.at) == req.plan
	}
	e.mu.Lock()
	return policyOK && e.runIntentLocked(req)
}

func (e *Engine) runIntentLocked(req runRequest) bool {
	if !e.admittedLocked(req.ticket) {
		return false
	}
	return req.source == runExplicit || e.wanted
}

// Start 和 Restart 可以建立运行意图。排队期间遇到 Stop 的旧请求不可重新授权。
func (e *Engine) Start() error   { return e.runExplicit(false) }
func (e *Engine) Restart() error { return e.runExplicit(true) }

func (e *Engine) runExplicit(restart bool) error {
	result, err := e.runExplicitFor(e.ticket(), restart)
	if result == actionSkipped {
		return errEngineRevoked
	}
	return err
}

func (e *Engine) runExplicitFor(ticket engineTicket, restart bool) (engineAction, error) {
	e.life.Lock()
	defer e.life.Unlock()

	e.mu.Lock()
	current := e.ticketLocked()
	if !restart && !ticket.duringStop && ticket.stopSeq == current.stopSeq && e.readyLocked(current) {
		e.mu.Unlock()
		return actionSatisfied, nil
	}
	if !e.admittedLocked(ticket) {
		e.mu.Unlock()
		return actionSkipped, nil
	}
	if e.core != nil && e.core.reaping {
		e.mu.Unlock()
		return actionFailed, errCoreReaping
	}
	e.intent++
	req := runRequest{ticket: e.ticketLocked(), source: runExplicit}
	e.mu.Unlock()
	if restart {
		result, err := e.restartLocked(req)
		if result == actionCompleted {
			e.app.noteRestart()
		}
		return result, err
	}
	return e.startLocked(req)
}

func (e *Engine) bootFor(ticket engineTicket) (engineAction, error) {
	e.life.Lock()
	defer e.life.Unlock()
	return e.startLocked(runRequest{ticket: ticket, source: runBoot})
}

func (e *Engine) startLocked(req runRequest) (engineAction, error) {
	allowed := e.lockRun(req)
	core := e.core
	e.mu.Unlock()
	if !allowed {
		return actionSkipped, nil
	}
	if core != nil {
		if req.source == runExplicit {
			return actionFailed, errCoreReaping
		}
		return actionSkipped, nil
	}

	e.ensureOvercommit()
	input := e.app.snapshotConfig()
	if err := e.app.writeConfig(input); err != nil {
		if !strings.Contains(err.Error(), "还没有订阅") && !strings.Contains(err.Error(), "没有可用的订阅") {
			return actionFailed, err
		}
		e.app.addLog("warning", "还没有订阅，内核将以最小配置启动（添加订阅后会自动重载）")
		if err := e.app.writeMinimalConfig(input.settings); err != nil {
			return actionFailed, err
		}
	}
	if !fileExists(e.app.mihomoPath) {
		return actionFailed, fmt.Errorf("找不到 mihomo 内核：%s", e.app.mihomoPath)
	}
	var control struct {
		Addr   string `json:"external-controller"`
		Secret string `json:"secret"`
		Rules  []any  `json:"rules"`
	}
	if err := readJSON(e.app.configPath(), &control); err != nil {
		return actionFailed, fmt.Errorf("读取控制端点失败：%w", err)
	}
	if e.app.clash == nil || "http://"+control.Addr != e.app.clash.base || control.Secret != e.app.clash.secret {
		return actionFailed, errors.New("内核控制端点或密钥与当前面板不一致，请重启面板后再启动内核")
	}
	_ = os.MkdirAll(filepath.Join(e.app.dataDir, "logs"), 0o755)
	if err := e.validateConfig(); err != nil {
		return actionFailed, err
	}
	resources := configuredRuleResources(control.Rules)
	// Capture before process start. A later resource update may race with the
	// new kernel and is conservatively reported as requiring another restart.
	loadedResources := e.resourceSignatures(resources)
	// 本地端点已有监听时，不能把其他服务的响应作为新工作核就绪的证据。
	conn, err := net.DialTimeout("tcp", control.Addr, time.Second)
	if err == nil {
		_ = conn.Close()
		return actionFailed, fmt.Errorf("内核控制端点已被占用：%s", control.Addr)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return actionFailed, fmt.Errorf("无法检查内核控制端点：%w", err)
	}

	e.rotateLog()
	lf, err := os.OpenFile(e.app.logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return actionFailed, fmt.Errorf("打开日志文件失败：%w", err)
	}
	cmd := exec.Command(e.app.mihomoPath, "-d", e.app.dataDir, "-f", e.app.configPath())
	cmd.Stdout, cmd.Stderr, cmd.Dir = lf, lf, e.app.dataDir
	cmd.Env = append(os.Environ(), "SAFE_PATHS=1")

	if !e.lockRun(req) {
		e.mu.Unlock()
		_ = lf.Close()
		return actionSkipped, nil
	}
	if err := cmd.Start(); err != nil {
		e.mu.Unlock()
		_ = lf.Close()
		return actionFailed, fmt.Errorf("启动内核失败：%w", err)
	}
	core = &workingCore{cmd: cmd, done: make(chan struct{})}
	e.core = core
	e.running = true
	e.startedAt = time.Now()
	e.lastErr = ""
	e.qualityPortUncertain = !qualityPortFits(e.app.qualityPortNum, input.settings)
	e.gen++
	req.ticket = e.ticketLocked()
	e.mu.Unlock()
	e.rulesCleanupDone = false
	e.rulesCleanupErr = nil

	go func() {
		waitErr := cmd.Wait()
		e.mu.Lock()
		core.waitErr = waitErr
		close(core.done)
		e.mu.Unlock()
		_ = lf.Close()
		e.coreExited(req.ticket.gen, core)
	}()
	e.app.invalidateCoreCache()
	e.app.addLog("info", fmt.Sprintf("mihomo 已启动（pid %d）", cmd.Process.Pid))

	if err := e.waitReady(req, core); err != nil {
		return e.abandonStartLocked(err)
	}
	hash := fileSHA256(e.app.configPath())
	allowed = e.lockRun(req)
	switch {
	case !allowed:
		err = errEngineRevoked
	case coreExited(core):
		err = errors.New("内核启动后立即退出，请查看日志")
	case !e.wanted:
		if err = setEngineWanted(e.app.dataDir, true); err != nil {
			err = fmt.Errorf("保存内核运行标记失败：%w", err)
		} else {
			e.wanted = true
		}
	}
	if err == nil {
		core.ready = true
		e.lastCfgHash = hash
		e.configuredResources = resources
		e.loadedResourceSignatures = loadedResources
	}
	e.mu.Unlock()
	if err != nil {
		return e.abandonStartLocked(err)
	}

	if _, err := e.applyIptablesLocked(req.ticket); err != nil {
		e.app.addLog("warning", "应用转发规则失败："+err.Error())
	}
	e.ensureGlobalSelector(req.ticket, input.settings.Mode)
	return actionCompleted, nil
}

func (e *Engine) waitReady(req runRequest, core *workingCore) error {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		allowed := e.lockRun(req)
		e.mu.Unlock()
		if !allowed {
			return errEngineRevoked
		}
		if coreExited(core) {
			return errors.New("内核启动后立即退出，请查看日志")
		}
		if version, err := e.app.clash.Version(); err == nil && version != "" {
			return nil
		}
		if waitClosed(core.done, 200*time.Millisecond) {
			return errors.New("内核启动后立即退出，请查看日志")
		}
	}
	return errors.New("内核启动超时（RESTful API 未就绪）")
}

func (e *Engine) abandonStartLocked(err error) (engineAction, error) {
	if cleanupErr := e.stopWorkingCoreLocked(); cleanupErr != nil {
		return actionFailed, errors.Join(err, cleanupErr)
	}
	if err == errEngineRevoked {
		return actionSkipped, nil
	}
	return actionFailed, err
}

func (e *Engine) coreExited(gen uint64, core *workingCore) {
	e.life.Lock()
	defer e.life.Unlock()
	e.mu.Lock()
	if e.gen != gen || e.core != core {
		e.mu.Unlock()
		return
	}
	e.retireCoreLocked()
	e.mu.Unlock()
	e.app.invalidateCoreCache()
	// 回收超时后的迟到 Wait 完成登记，清理结果仍归同一代。
	_ = e.cleanupRulesLocked()
	if core.reaping {
		e.app.addLog("info", "已确认待回收的 mihomo 进程退出")
		return
	}
	if core.waitErr != nil {
		e.setErr(fmt.Sprintf("进程退出：%v", core.waitErr))
		e.app.addLog("error", fmt.Sprintf("mihomo 进程退出：%v", core.waitErr))
	} else {
		e.app.addLog("warning", "mihomo 进程已退出")
	}
}

func (e *Engine) retireCoreLocked() {
	e.core = nil
	e.running = false
	e.lastCfgHash = ""
	e.configuredResources = 0
	e.loadedResourceSignatures = nil
}

func (e *Engine) Stop() error {
	e.mu.Lock()
	e.stopSeq++
	e.intent++
	e.wanted = false
	e.stopping++
	e.mu.Unlock()

	e.life.Lock()
	defer e.life.Unlock()
	defer func() {
		e.mu.Lock()
		e.stopping--
		e.mu.Unlock()
	}()
	markerErr := setEngineWanted(e.app.dataDir, false)
	if markerErr != nil {
		markerErr = fmt.Errorf("删除内核运行标记失败，面板重启后仍可能自动启动：%w", markerErr)
		e.app.addLog("error", markerErr.Error())
	}
	return errors.Join(markerErr, e.stopWorkingCoreLocked())
}

// Shutdown 关闭本面板的内核准入，并保留磁盘运行标记。
func (e *Engine) Shutdown() error {
	e.mu.Lock()
	if !e.closing {
		e.closing = true
		close(e.stopWatch)
	}
	e.mu.Unlock()

	e.life.Lock()
	defer e.life.Unlock()
	return e.stopWorkingCoreLocked()
}

func (e *Engine) stopWorkingCoreLocked() error {
	return e.stopCoreLocked(7*time.Second, 2*time.Second)
}

func (e *Engine) stopCoreLocked(termWait, killWait time.Duration) error {
	e.mu.Lock()
	core := e.core
	if core != nil {
		core.reaping = true
		core.ready = false
	}
	e.mu.Unlock()

	cleanupErr := e.cleanupRulesLocked()
	if core == nil {
		return cleanupErr
	}
	e.app.invalidateCoreCache()
	if !coreExited(core) && core.cmd.Process != nil {
		_ = core.cmd.Process.Signal(syscall.SIGTERM)
	}
	if !waitClosed(core.done, termWait) {
		if core.cmd.Process != nil {
			_ = core.cmd.Process.Kill()
		}
		if !waitClosed(core.done, killWait) {
			e.app.addLog("error", errCoreReaping.Error())
			return errors.Join(cleanupErr, errCoreReaping)
		}
	}
	e.mu.Lock()
	e.retireCoreLocked()
	e.mu.Unlock()
	e.app.addLog("info", "mihomo 已停止")
	return cleanupErr
}

// cleanupRulesLocked 由 life 保护。面板未登记过工作核时，首次停止可清理
// 启动前残留；每次登记工作核重新开启本代的唯一清理机会。
func (e *Engine) cleanupRulesLocked() error {
	if !e.rulesCleanupDone {
		e.rulesCleanupDone = true
		if err := e.ClearIptables(); err != nil {
			e.rulesCleanupErr = fmt.Errorf("清理转发规则失败：%w", err)
			e.app.addLog("error", e.rulesCleanupErr.Error())
		}
	}
	return e.rulesCleanupErr
}

func waitClosed(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	default:
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func (e *Engine) restartLocked(req runRequest) (engineAction, error) {
	allowed := e.lockRun(req) &&
		(req.source == runExplicit || e.readyLocked(req.ticket))
	if allowed && e.core != nil {
		// 先接管本代，Stop 如在此后到达，会在启动前撤销本次重启资格。
		e.core.ready = false
		e.core.reaping = true
		req.restartStarted = true
	}
	e.mu.Unlock()
	if !allowed {
		return actionSkipped, nil
	}
	if err := e.stopWorkingCoreLocked(); err != nil {
		return actionFailed, err
	}
	time.Sleep(500 * time.Millisecond)
	result, err := e.startLocked(req)
	if req.source == runScheduled && req.restartStarted && result == actionSkipped {
		return actionInterrupted, nil
	}
	return result, err
}

// 维护只在申请时的运行代接管重启。恢复沿用本次操作的意图序号，
// 只允许接管原工作核或这次启动尝试留下的已回收代。
func (e *Engine) maintenanceTarget() *engineTicket {
	e.mu.Lock()
	defer e.mu.Unlock()
	ticket := e.ticketLocked()
	if !e.readyLocked(ticket) {
		return nil
	}
	return &ticket
}

func (e *Engine) restartForMaintenance(target *engineTicket) (engineAction, engineTicket, error) {
	if target == nil {
		return actionSkipped, engineTicket{}, nil
	}
	e.life.Lock()
	defer e.life.Unlock()
	ticket := *target
	result, err := e.restartLocked(runRequest{ticket: ticket, source: runMaintenance})
	if result == actionFailed {
		ticket.gen = e.ticket().gen
	}
	return result, ticket, err
}

func (e *Engine) recoverForMaintenance(ticket engineTicket) (engineAction, error) {
	e.life.Lock()
	defer e.life.Unlock()
	return e.startLocked(runRequest{ticket: ticket, source: runMaintenance})
}
