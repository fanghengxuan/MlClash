package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// iptables nat 链名。MIHOMO* 是 2.x 的旧链，升级时通过 cleanupLegacyIptables 清理。
const (
	natChain       = "MLCLASH"
	outChain       = "MLCLASH_OUT"
	natChain6      = "MLCLASH6"
	outChain6      = "MLCLASH6_OUT"
	legacyNatChain = "MIHOMO"
	legacyOutChain = "MIHOMO_OUT"
)

// Engine 负责 mihomo 进程生命周期与 iptables 透明代理规则。
type Engine struct {
	app *App

	// life 串行化进程接管、配置应用和转发操作。mu 独立接受停止请求。
	life sync.Mutex
	// iptMu 串行化 iptables 读写，避免看门狗与 Stop 交错。
	iptMu sync.Mutex

	mu        sync.Mutex
	core      *workingCore
	running   bool
	startedAt time.Time
	lastErr   string
	// lastCfgHash 是内核最近一次成功加载的配置哈希。设置保存时用它判断
	// 配置是否真的变化，避免只为 UA/密码这类不影响内核的字段重新解析 geosite。
	lastCfgHash string
	// A live load may have moved the listener away from the startup preference.
	// A new core evaluates the preference against its own startup settings.
	qualityPortUncertain bool
	// configuredResources 记录最近一次为本代构建并交给核心的规则引用。
	configuredResources ruleResource
	// loadedResourceSignatures 是最近一次实际交给 mihomo 的资源文件签名。
	// 文件随后被替换但配置哈希不变时，它仍指向内核继承的旧数据。
	loadedResourceSignatures map[ruleResource]string
	// gen 在登记工作核时递增，intent 在人工操作接管时递增。
	gen, intent, stopSeq uint64
	wanted, closing      bool
	stopping             int

	// 清理结果由 life 保护，覆盖无核兜底或当前登记代。
	rulesCleanupDone bool
	rulesCleanupErr  error

	applied   bool
	lastApply int64

	watchOnce sync.Once
	stopWatch chan struct{}

	// 自动恢复（内核意外退出后拉起）
	recoverMu       sync.Mutex
	recoverAttempts int
	recoverNextAt   time.Time
	recoverState    recoveryState
}

func NewEngine(app *App) *Engine {
	return &Engine{app: app, wanted: engineWanted(app.dataDir), stopWatch: make(chan struct{})}
}

func (e *Engine) Prepare() error {
	for _, d := range []string{"providers", "rules", "logs"} {
		_ = os.MkdirAll(filepath.Join(e.app.dataDir, d), 0o755)
	}
	if !fileExists(e.app.mihomoPath) {
		return fmt.Errorf("找不到 mihomo 内核：%s", e.app.mihomoPath)
	}
	return nil
}

func (e *Engine) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runningLocked()
}

// waitCoreReady 等待 mihomo 的 external-controller 真正可用。
// Running() 在进程启动后立刻为 true，但 API 可能还要 1–3 秒（GEOSITE 加载时更久）。
func (e *Engine) waitCoreReady(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !e.Running() {
			return false
		}
		if _, err := e.app.clash.Version(); err == nil {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func (e *Engine) PID() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.runningLocked() || e.core == nil || e.core.cmd == nil || e.core.cmd.Process == nil {
		return 0
	}
	return e.core.cmd.Process.Pid
}

func (e *Engine) Uptime() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.runningLocked() {
		return 0
	}
	return int64(time.Since(e.startedAt).Seconds())
}

func (e *Engine) Applied() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.applied
}

// rulesPresent 实测 nat 表里的跳转与 REDIRECT 规则是否还在。
// applied 只是内存状态：防火墙重启会清掉链，但不会通知面板；
// 看门狗必须实测，否则永远不会发现规则被重置。
func (e *Engine) rulesPresent() bool {
	if os.Getenv("MLCLASH_NO_IPTABLES") == "1" {
		return true
	}
	s := e.app.settingsSnapshot()
	lanIf := s.LanIf
	if lanIf == "" {
		lanIf = "br0"
	}
	if err := e.ipt("-t", "nat", "-C", "PREROUTING", "-i", lanIf, "-j", natChain); err != nil {
		return false
	}
	if err := e.ipt("-t", "nat", "-C", natChain, "-p", "tcp", "-j", "REDIRECT",
		"--to-ports", itoa(s.RedirPort)); err != nil {
		return false
	}
	if ip6tablesAvailable() {
		if p := e.lanIPv6Prefix(lanIf); p != "" {
			if err := e.ip6t("-t", "nat", "-C", "PREROUTING", "-i", lanIf, "-j", natChain6); err != nil {
				return false
			}
			if err := e.ip6t("-t", "nat", "-C", natChain6, "-p", "tcp", "-j", "REDIRECT",
				"--to-ports", itoa(s.RedirPort)); err != nil {
				return false
			}
			if err := e.ip6t("-t", "nat", "-C", natChain6, "-d", p, "-j", "RETURN"); err != nil {
				return false
			}
		}
	}
	return true
}

func (e *Engine) LastApply() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastApply
}

// ensureOvercommit 处理 gnuton/Merlin 默认的 vm.overcommit_memory=2。
// 严格 overcommit 下，slim 内核的 Go 运行时会在启动阶段报
// "runtime: out of memory"；koolshare 固件默认是 0，所以此前没暴露。
func (e *Engine) ensureOvercommit() {
	const p = "/proc/sys/vm/overcommit_memory"
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	if strings.TrimSpace(string(b)) != "2" {
		return
	}
	if err := os.WriteFile(p, []byte("0\n"), 0o644); err != nil {
		e.app.addLog("warning", "vm.overcommit_memory=2，调整失败，内核可能无法启动："+err.Error())
		return
	}
	e.app.addLog("info", "已将 vm.overcommit_memory 从 2 调整为 0（slim 内核启动需要）")
}

func (e *Engine) rotateLog() {
	p := e.app.logPath()
	if fi, err := os.Stat(p); err == nil && fi.Size() > 2<<20 {
		_ = os.Remove(p + ".1")
		_ = os.Rename(p, p+".1")
	}
}

// validateConfig 调 `mihomo -t` 校验配置。配置内容与内核都没变时复用上次结果，
// 避免每次启动都在路由器上重跑一遍（对 UPX 压缩过的内核尤其省时间）。
func (e *Engine) validateConfig() error {
	cfgData, err := os.ReadFile(e.app.configPath())
	if err != nil {
		return fmt.Errorf("读取配置失败：%v", err)
	}
	binInfo, err := os.Stat(e.app.mihomoPath)
	if err != nil {
		return fmt.Errorf("读取内核失败：%v", err)
	}
	sum := sha256.Sum256(cfgData)
	stamp := fmt.Sprintf("%x|%d|%d", sum, binInfo.Size(), binInfo.ModTime().UnixNano())
	stampPath := filepath.Join(e.app.dataDir, ".config.stamp")
	if b, err := os.ReadFile(stampPath); err == nil && strings.TrimSpace(string(b)) == stamp {
		return nil
	}

	out, err := run(90*time.Second, e.app.mihomoPath, "-t", "-d", e.app.dataDir, "-f", e.app.configPath())
	if err != nil {
		e.setErr("配置校验失败")
		return fmt.Errorf("配置校验失败：%s", tail(out, 700))
	}
	_ = writeFileAtomic(stampPath, []byte(stamp), 0o600)
	return nil
}

func (e *Engine) setErr(s string) {
	e.mu.Lock()
	e.lastErr = s
	e.mu.Unlock()
}

// writeMinimalConfig 在「还没有订阅」时写一份能让内核跑起来的最小配置。
func (a *App) writeMinimalConfig(s Settings) error {
	cfg := map[string]any{
		"mixed-port":          s.MixedPort,
		"redir-port":          s.RedirPort,
		"allow-lan":           s.AllowLan,
		"bind-address":        "*",
		"mode":                s.Mode,
		"log-level":           s.LogLevel,
		"external-controller": "127.0.0.1:" + itoa(s.APIPort),
		"secret":              s.ClashSecret,
		"proxy-groups":        []any{},
		"rules":               []any{"MATCH,DIRECT"},
	}
	return writeJSONAtomic(a.configPath(), cfg)
}

func fileSHA256(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)
}

// Reload 重新生成配置并热重载。
// 不再额外跑一遍 `mihomo -t`：ReloadConfig 本身会解析并拒绝非法配置，
// 旧配置会被还原、运行中的内核继续用旧配置。GEOSITE 启用后 `mihomo -t`
// 每次要加载 4MB geosite（约 3 秒），设置保存会明显变慢。
func (e *Engine) Reload() error {
	result, err := e.reloadFor(e.ticket(), true)
	if result == actionSkipped {
		return errEngineRevoked
	}
	return err
}

func (e *Engine) reloadFor(ticket engineTicket, explicit bool) (engineAction, error) {
	e.life.Lock()
	defer e.life.Unlock()
	return e.reloadLocked(ticket, explicit, committedRuleResource{})
}

func (e *Engine) reloadLocked(ticket engineTicket, explicit bool, resource committedRuleResource) (engineAction, error) {
	e.mu.Lock()
	core := e.core
	admitted := e.admittedLocked(ticket)
	ready := e.readyLocked(ticket)
	e.mu.Unlock()
	if !admitted || !resource.current(e.app) {
		return actionSkipped, nil
	}
	if !ready {
		if !explicit {
			return actionSkipped, nil
		}
		if core != nil {
			return actionFailed, errCoreReaping
		}
	}

	var oldCfg []byte
	if core != nil {
		oldCfg, _ = os.ReadFile(e.app.configPath())
	}
	input := e.app.snapshotConfig()
	cfg, err := e.app.buildConfig(input)
	if err != nil {
		if resource.kind != 0 &&
			(strings.Contains(err.Error(), "还没有订阅") || strings.Contains(err.Error(), "没有可用的订阅")) {
			return actionSkipped, nil
		}
		return actionFailed, err
	}
	rules, _ := cfg["rules"].([]any)
	resources := configuredRuleResources(rules)
	if resource.kind != 0 && resources&resource.kind == 0 {
		return actionSkipped, nil
	}
	e.mu.Lock()
	if !e.admittedLocked(ticket) || (core != nil && !e.readyLocked(ticket)) || !resource.current(e.app) {
		e.mu.Unlock()
		return actionSkipped, nil
	}
	err = writeJSONAtomic(e.app.configPath(), cfg)
	e.mu.Unlock()
	if err != nil {
		return actionFailed, err
	}
	if core == nil {
		return actionCompleted, nil
	}
	newHash := fileSHA256(e.app.configPath())
	// life 保持本代所有权。通过下方准入的 REST 请求由随后进入 life 的 Stop 收尾。
	e.mu.Lock()
	ready = e.readyLocked(ticket) && resource.current(e.app)
	sameAsRunning := e.lastCfgHash != "" && e.lastCfgHash == newHash
	if ready && !sameAsRunning && !qualityPortFits(e.app.qualityPortNum, input.settings) {
		e.qualityPortUncertain = true
	}
	e.mu.Unlock()
	if !ready {
		return actionSkipped, nil
	}
	if !sameAsRunning {
		if err := e.app.clash.ReloadConfig(e.app.configPath()); err != nil {
			if oldCfg != nil {
				_ = writeFileAtomic(e.app.configPath(), oldCfg, 0o600)
			}
			e.app.addLog("warning", "热重载失败，当前内核继续使用旧配置："+err.Error())
			return actionFailed, err
		}
		e.mu.Lock()
		e.lastCfgHash = newHash
		e.configuredResources = resources
		// mihomo may retain Geo matcher caches across PUT /configs. Only a new
		// kernel start (or a proven cache-refresh operation) advances loaded
		// resource generations; an ordinary reload does not.
		e.mu.Unlock()
		e.app.addLog("info", "配置已热重载")
	}
	result, err := e.applyIptablesLocked(ticket)
	if err != nil {
		e.app.addLog("warning", "刷新转发规则失败："+err.Error())
	}
	e.ensureGlobalSelector(ticket, input.settings.Mode)
	e.app.invalidateCoreCache()
	if sameAsRunning && result == actionSkipped {
		return actionSkipped, nil
	}
	return actionCompleted, nil
}

// ensureGlobalSelector 让 mihomo 内置的 GLOBAL 选择器跟随主策略组。
// mihomo 的 GLOBAL 默认是 DIRECT；面板切到「全局」模式时如果没有显式设置，
// 所有流量仍然直连，设置看起来保存成功但实际不生效。
func (e *Engine) ensureGlobalSelector(ticket engineTicket, mode string) {
	if mode != "global" || !e.ready(ticket) {
		return
	}
	proxies, err := e.app.clash.Proxies()
	if err != nil {
		e.app.addLog("warning", "读取 GLOBAL 选择器失败："+err.Error())
		return
	}
	g, ok := proxies["GLOBAL"]
	if !ok {
		return
	}
	if g.Now == groupMain {
		return
	}
	contained := false
	for _, name := range g.All {
		if name == groupMain {
			contained = true
			break
		}
	}
	if !contained {
		return // 无订阅的最小配置里没有主组
	}
	if !e.ready(ticket) {
		return
	}
	if err := e.app.clash.Select("GLOBAL", groupMain); err != nil {
		e.app.addLog("warning", "设置 GLOBAL 选择器失败："+err.Error())
		return
	}
	e.app.addLog("info", "全局模式：GLOBAL 已切换到 "+groupMain)
}

// recoverBackoff 是自动恢复的退避序列（第 N 次失败后等多久再试）。
var recoverBackoff = []time.Duration{
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute,
}

// recoveryState 记录自动恢复的尝试情况，供状态接口与界面展示。
type recoveryState struct {
	Attempts  int    `json:"attempts"`
	LastErr   string `json:"lastErr"`
	NextAt    int64  `json:"nextAt"`
	Recovered int64  `json:"recovered"`
}

// maybeAutoRecover 在内核本该运行却不在运行时尝试拉起（带退避）。
func (e *Engine) maybeAutoRecover(now time.Time) {
	e.recoverFor(e.ticket(), now)
}

func (e *Engine) recoverFor(ticket engineTicket, now time.Time) {
	e.life.Lock()
	defer e.life.Unlock()

	e.recoverMu.Lock()
	due := !now.Before(e.recoverNextAt)
	attempt := e.recoverAttempts + 1
	e.recoverMu.Unlock()
	if !due {
		return
	}
	result, err := e.startLocked(runRequest{ticket: ticket, source: runRecovery})
	switch result {
	case actionFailed:
		idx := min(attempt-1, len(recoverBackoff)-1)
		e.recoverMu.Lock()
		e.recoverAttempts = attempt
		e.recoverNextAt = now.Add(recoverBackoff[idx])
		e.recoverState = recoveryState{Attempts: attempt, LastErr: err.Error(), NextAt: e.recoverNextAt.Unix()}
		e.recoverMu.Unlock()
		e.app.addLog("error", fmt.Sprintf("第 %d 次自动恢复失败：%v", attempt, err))
	case actionCompleted:
		e.recoverMu.Lock()
		e.recoverAttempts = 0
		e.recoverNextAt = time.Time{}
		e.recoverState = recoveryState{Recovered: now.Unix()}
		e.recoverMu.Unlock()
		e.app.addLog("info", "内核已自动恢复运行")
	}
}

// RecoverState 返回自动恢复的可展示状态。
func (e *Engine) RecoverState() recoveryState {
	e.recoverMu.Lock()
	defer e.recoverMu.Unlock()
	return e.recoverState
}

func (e *Engine) startWatchdog() {
	e.watchOnce.Do(func() {
		go func() {
			t := time.NewTicker(45 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-e.stopWatch:
					return
				case <-t.C:
					ticket := e.ticket()
					if e.ready(ticket) && !e.rulesPresent() {
						result, err := e.applyIptablesFor(ticket)
						if err != nil {
							e.app.addLog("warning", "转发规则被重置，恢复失败："+err.Error())
						} else if result == actionCompleted {
							e.app.addLog("info", "转发规则已被重置，已自动恢复")
						}
					}
					// 内核意外退出（崩溃 / 定时重启失败 / 被 OOM 杀掉）时自动拉起：
					// 按本面板运行意图和自启开关决定是否恢复。
					e.maybeAutoRecover(time.Now())
				}
			}
		}()
	})
}

// ---------- 定时重启 ----------

// restartEveryCheck 是定时重启的检查周期。
const restartEveryCheck = 60 * time.Second

// restartFailedCooldown 是重启失败后的冷却时间，避免每分钟重试刷屏。
const restartFailedCooldown = 10 * time.Minute

// restartAtPattern 是「每天固定时刻」的合法格式：HH:MM。
var restartAtPattern = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// restartState 持久化到 dataDir/restart.json，供重启调度与面板展示使用。
type restartState struct {
	LastRestartAt int64  `json:"lastRestartAt"` // 上次成功重启的时间戳（0=没有）
	LastDailyDate string `json:"lastDailyDate"` // 固定时刻重启最近一次执行的日期（YYYY-MM-DD）
}

func (a *App) restartStatePath() string { return filepath.Join(a.dataDir, "restart.json") }

// parseHHMM 解析 "HH:MM"，返回时、分。
func parseHHMM(v string) (int, int, bool) {
	t := strings.TrimSpace(v)
	if !restartAtPattern.MatchString(t) {
		return 0, 0, false
	}
	parts := strings.SplitN(t, ":", 2)
	hh, err1 := atoiSafe(parts[0])
	mm, err2 := atoiSafe(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return hh, mm, true
}

// loadRestartState 读取重启进度；文件不存在或损坏时保持零值，不影响启动。
func (a *App) loadRestartState() {
	b, err := os.ReadFile(a.restartStatePath())
	if err != nil {
		return
	}
	var st restartState
	if json.Unmarshal(b, &st) != nil {
		return
	}
	a.restartMu.Lock()
	a.lastRestartAt = st.LastRestartAt
	a.lastDailyDate = st.LastDailyDate
	a.restartMu.Unlock()
}

// lastRestart 返回上次成功重启的时间戳（0 表示没有记录）。
func (a *App) lastRestart() int64 {
	a.restartMu.Lock()
	defer a.restartMu.Unlock()
	return a.lastRestartAt
}

// noteRestart 记录一次由用户触发的重启（调度会据此顺延周期计时）。
func (a *App) noteRestart() {
	a.restartMu.Lock()
	a.lastRestartAt = time.Now().Unix()
	st := restartState{LastRestartAt: a.lastRestartAt, LastDailyDate: a.lastDailyDate}
	a.restartMu.Unlock()
	_ = writeJSONAtomic(a.restartStatePath(), st)
}

// nextRestartAt 估算下一次定时重启的时间戳；算不出时返回 0。
func (a *App) nextRestartAt(now time.Time) int64 {
	a.mu.RLock()
	s := a.settings
	a.mu.RUnlock()

	// 「启用定时重启」是总开关：关闭时既不做周期重启，也不做固定时刻重启。
	if !s.AutoRestart {
		return 0
	}

	var next int64
	if s.RestartAt != "" {
		if hh, mm, ok := parseHHMM(s.RestartAt); ok {
			t := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
			for !t.After(now) {
				t = t.AddDate(0, 0, 1)
			}
			next = t.Unix()
		}
	}
	if s.AutoRestart && s.RestartEveryHours > 0 {
		last := a.lastRestart()
		if last == 0 {
			last = a.startedAt.Unix()
		}
		if at := last + int64(s.RestartEveryHours)*3600; next == 0 || at < next {
			next = at
		}
	}
	return next
}

// restartScheduler 每 60 秒检查一次定时重启条件。
func (a *App) restartScheduler() {
	t := time.NewTicker(restartEveryCheck)
	defer t.Stop()
	for range t.C {
		a.checkScheduledRestart(time.Now())
	}
}

type restartPlan struct {
	at        time.Time
	reason    string
	dailyDate string
}

func (a *App) scheduledRestartDue(now time.Time) restartPlan {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.scheduledRestartDueLocked(now)
}

func (a *App) scheduledRestartDueLocked(now time.Time) restartPlan {
	s := a.settings
	if !s.AutoRestart {
		return restartPlan{}
	}

	a.restartMu.Lock()
	defer a.restartMu.Unlock()
	if now.Before(a.restartCooldown) {
		return restartPlan{}
	}

	today := now.Format("2006-01-02")
	if hh, mm, ok := parseHHMM(s.RestartAt); ok && a.lastDailyDate != today {
		if now.Hour()*60+now.Minute() >= hh*60+mm {
			return restartPlan{now, "每天 " + s.RestartAt + " 定时重启", today}
		}
	}
	last := a.lastRestartAt
	if last == 0 {
		last = a.startedAt.Unix()
	}
	if s.RestartEveryHours > 0 && now.Unix()-last >= int64(s.RestartEveryHours)*3600 {
		return restartPlan{now, "每 " + itoa(s.RestartEveryHours) + " 小时定时重启", ""}
	}
	return restartPlan{}
}

func (a *App) checkScheduledRestart(now time.Time) {
	ticket := a.engine.ticket()
	if !a.engine.ready(ticket) {
		return
	}
	if plan := a.scheduledRestartDue(now); plan.reason != "" {
		a.performScheduledRestart(ticket, plan)
	}
}

// restartEngine 是定时重启的注入点，单测可在同一授权检查下替换执行。
var restartEngine = (*Engine).restartLocked

func (a *App) performScheduledRestart(ticket engineTicket, plan restartPlan) {
	e := a.engine
	e.life.Lock()
	defer e.life.Unlock()

	req := runRequest{ticket: ticket, source: runScheduled, plan: plan}
	allowed := e.lockRun(req) && e.readyLocked(ticket)
	e.mu.Unlock()
	if !allowed {
		return
	}
	result, err := restartEngine(e, req)
	if result == actionSkipped || result == actionSatisfied {
		return
	}
	a.addLog("info", "定时重启内核："+plan.reason)

	a.restartMu.Lock()
	if plan.dailyDate != "" {
		a.lastDailyDate = plan.dailyDate
	}
	switch result {
	case actionFailed:
		a.restartCooldown = time.Now().Add(restartFailedCooldown)
	case actionCompleted:
		a.lastRestartAt = time.Now().Unix()
	}
	st := restartState{LastRestartAt: a.lastRestartAt, LastDailyDate: a.lastDailyDate}
	a.restartMu.Unlock()

	if werr := writeJSONAtomic(a.restartStatePath(), st); werr != nil {
		a.addLog("warn", "记录定时重启状态失败："+werr.Error())
	}
	if err != nil {
		a.addLog("error", "定时重启失败："+err.Error())
		return
	}
	if result == actionInterrupted {
		a.addLog("warning", "定时重启已停止旧内核，后续启动已取消")
		return
	}
	a.addLog("info", "定时重启完成")
}

// atoiSafe 解析十进制非负整数（用于 HH:MM 拆分）。
func atoiSafe(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("空数字")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("非数字")
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

// ---------- iptables ----------

func iptablesBin() string {
	if p, err := exec.LookPath("iptables"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/sbin/iptables", "/sbin/iptables", "/usr/bin/iptables"} {
		if fileExists(p) {
			return p
		}
	}
	return "iptables"
}

func (e *Engine) ipt(args ...string) error {
	out, err := run(8*time.Second, iptablesBin(), args...)
	if err != nil {
		return fmt.Errorf("iptables %s: %s", strings.Join(args, " "), tail(out, 200))
	}
	return nil
}

func ip6tablesBin() string {
	if p, err := exec.LookPath("ip6tables"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/sbin/ip6tables", "/sbin/ip6tables", "/usr/bin/ip6tables"} {
		if fileExists(p) {
			return p
		}
	}
	return "ip6tables"
}

func ip6tablesAvailable() bool {
	_, err := exec.LookPath(ip6tablesBin())
	return err == nil
}

func (e *Engine) ip6t(args ...string) error {
	out, err := run(8*time.Second, ip6tablesBin(), args...)
	if err != nil {
		return fmt.Errorf("ip6tables %s: %s", strings.Join(args, " "), tail(out, 200))
	}
	return nil
}

func (e *Engine) preroutingIfaces6(chain string) []string {
	out, err := run(8*time.Second, ip6tablesBin(), "-t", "nat", "-S", "PREROUTING")
	if err != nil {
		return nil
	}
	return parsePreroutingIfaces(out, chain)
}

// lanIPv6Prefix 返回局域网接口的全局 /64 前缀，用于避免把 LAN-LAN IPv6 流量
// 也重定向进 mihomo。没有全局 IPv6 时返回空。
func (e *Engine) lanIPv6Prefix(lanIf string) string {
	ifc, err := net.InterfaceByName(lanIf)
	if err != nil {
		return ""
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return ""
	}
	fallback := ""
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP.To16()
		if ip == nil || ip.To4() != nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
			ip.IsMulticast() || ip.IsUnspecified() {
			continue
		}
		prefix := ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
		if ip.IsPrivate() {
			if fallback == "" {
				fallback = prefix
			}
			continue
		}
		return prefix
	}
	return fallback
}

// parsePreroutingIfaces 从 `iptables -t nat -S PREROUTING` 输出里
// 找出所有跳到指定链的接口。切换 lanIf 后旧接口的跳转不会自己消失，
// 必须按实际现状清理，否则新设置根本没生效。
func parsePreroutingIfaces(out, chain string) []string {
	var ifaces []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 6 && f[0] == "-A" && f[1] == "PREROUTING" &&
			f[2] == "-i" && f[4] == "-j" && f[5] == chain {
			ifaces = append(ifaces, f[3])
		}
	}
	return ifaces
}

// preroutingIfaces 实测当前 nat PREROUTING 里跳到指定链的接口。
func (e *Engine) preroutingIfaces(chain string) []string {
	out, err := run(8*time.Second, iptablesBin(), "-t", "nat", "-S", "PREROUTING")
	if err != nil {
		return nil
	}
	return parsePreroutingIfaces(out, chain)
}

// cleanupLegacyIptables 移除 2.x 留下的 MIHOMO/MIHOMO_OUT 跳转与链。
// 升级到 MlClash 3.0 后第一次启动/清理时调用，避免旧链继续劫持流量。
func (e *Engine) cleanupLegacyIptables() {
	for _, iface := range e.preroutingIfaces(legacyNatChain) {
		_ = e.ipt("-t", "nat", "-D", "PREROUTING", "-i", iface, "-j", legacyNatChain)
	}
	for i := 0; i < 5; i++ {
		if err := e.ipt("-t", "nat", "-D", "OUTPUT", "-j", legacyOutChain); err != nil {
			break
		}
	}
	_ = e.ipt("-t", "nat", "-F", legacyNatChain)
	_ = e.ipt("-t", "nat", "-X", legacyNatChain)
	_ = e.ipt("-t", "nat", "-F", legacyOutChain)
	_ = e.ipt("-t", "nat", "-X", legacyOutChain)
}

var (
	reServerJSON = regexp.MustCompile(`"server"\s*:\s*"([^"]+)"`)
	// 订阅 provider 常是压缩成一行的 YAML：
	//   - { name: x, type: anytls, server: 1.2.3.4, port: 443 }
	// server 不在行首，旧正则匹配不到，导致代理服务器 IP 从未进入 bypass 列表，
	// 打开「代理路由器自身」时会回环。
	reServerYAML = regexp.MustCompile(`(?m)(^|[\s,{])server\s*:\s*"?([^\s",}]+)`)
)

// proxyServerIPs 扫描 provider 文件里的服务器地址并尽量解析成 IP，
// 用于在规则里放行「到代理服务器本身」的流量，避免回环。
func (e *Engine) proxyServerIPs() []string {
	seen := map[string]bool{}
	var out []string
	entries, err := os.ReadDir(filepath.Join(e.app.dataDir, "providers"))
	if err != nil {
		return nil
	}
	var hosts []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(e.app.dataDir, "providers", ent.Name()))
		if err != nil {
			continue
		}
		text := string(b)
		for _, m := range reServerJSON.FindAllStringSubmatch(text, -1) {
			hosts = append(hosts, m[1])
		}
		for _, m := range reServerYAML.FindAllStringSubmatch(text, -1) {
			hosts = append(hosts, m[2])
		}
	}
	for _, h := range hosts {
		h = strings.Trim(h, `"'`)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		if ip := net.ParseIP(h); ip != nil {
			if ip.To4() == nil {
				continue // iptables 里加的是 /32，IPv6 不能直接照搬
			}
			out = append(out, h)
			continue
		}
		ips, err := net.LookupHost(h)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			p := net.ParseIP(ip)
			if p != nil && p.To4() != nil && !seen[ip] {
				seen[ip] = true
				out = append(out, ip)
			}
		}
	}
	// 订阅节点可能很多；上限太高会让 iptables 重建变慢，256 足够覆盖常见机场。
	if len(out) > 256 {
		out = out[:256]
	}
	return out
}

// ApplyIptables 建立 nat 表转发链，将 LAN 的 TCP 流量重定向到 redir 端口。
func (e *Engine) ApplyIptables() error {
	_, err := e.applyIptablesFor(e.ticket())
	return err
}

func (e *Engine) applyIptablesFor(ticket engineTicket) (engineAction, error) {
	e.life.Lock()
	defer e.life.Unlock()
	return e.applyIptablesLocked(ticket)
}

func (e *Engine) applyIptablesLocked(ticket engineTicket) (engineAction, error) {
	e.iptMu.Lock()
	defer e.iptMu.Unlock()

	// life 保留本次规则写入的所有权，随后进入的 Stop 负责清理。
	if !e.ready(ticket) {
		return actionSkipped, nil
	}
	if err := e.writeIptablesLocked(); err != nil {
		return actionFailed, err
	}
	return actionCompleted, nil
}

func (e *Engine) writeIptablesLocked() error {
	if os.Getenv("MLCLASH_NO_IPTABLES") == "1" {
		e.mu.Lock()
		e.applied = true
		e.lastApply = time.Now().Unix()
		e.mu.Unlock()
		return nil
	}

	// 升级到 3.0 后先清掉 2.x 的 MIHOMO 链，避免旧跳转继续劫持流量。
	e.cleanupLegacyIptables()

	s := e.app.settingsSnapshot()
	lanIf := s.LanIf
	if lanIf == "" {
		lanIf = "br0"
	}

	_ = e.ipt("-t", "nat", "-N", natChain)
	_ = e.ipt("-t", "nat", "-F", natChain)

	bypass := []string{
		"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
	}
	for _, ip := range e.proxyServerIPs() {
		bypass = append(bypass, ip+"/32")
	}
	for _, cidr := range bypass {
		if err := e.ipt("-t", "nat", "-A", natChain, "-d", cidr, "-j", "RETURN"); err != nil {
			return err
		}
	}
	if err := e.ipt("-t", "nat", "-A", natChain, "-p", "tcp", "-j", "REDIRECT", "--to-ports", itoa(s.RedirPort)); err != nil {
		return err
	}

	// 切换过 lanIf 时先拆掉旧接口的跳转，否则旧规则仍然把流量送进 MLCLASH，
	// 面板显示已换接口、实际转发路径没变。
	for _, iface := range e.preroutingIfaces(natChain) {
		if iface != lanIf {
			_ = e.ipt("-t", "nat", "-D", "PREROUTING", "-i", iface, "-j", natChain)
		}
	}
	if err := e.ipt("-t", "nat", "-C", "PREROUTING", "-i", lanIf, "-j", natChain); err != nil {
		if err := e.ipt("-t", "nat", "-I", "PREROUTING", "1", "-i", lanIf, "-j", natChain); err != nil {
			return err
		}
	}

	// TCP MSS 钳制：内核转发的 SYN 统一把 MSS 压到路径 MTU，
	// 否则客户端仍按 1500 发大包，遇到 MTU 更小的代理出口时会出现「下载正常、上传到几 MB 就卡死/重置」。
	if err := e.ipt("-t", "mangle", "-C", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN",
		"-j", "TCPMSS", "--clamp-mss-to-pmtu"); err != nil {
		_ = e.ipt("-t", "mangle", "-A", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN",
			"-j", "TCPMSS", "--clamp-mss-to-pmtu")
	}

	// 阻断 QUIC，迫使浏览器/App 回落到 TCP（否则 UDP 会绕过 redir）
	if s.BlockQuic {
		if err := e.ipt("-C", "FORWARD", "-p", "udp", "--dport", "443", "-j", "REJECT"); err != nil {
			_ = e.ipt("-I", "FORWARD", "1", "-p", "udp", "--dport", "443", "-j", "REJECT")
		}
	} else {
		_ = e.ipt("-D", "FORWARD", "-p", "udp", "--dport", "443", "-j", "REJECT")
	}

	// 可选：代理路由器自身流量（experimental）
	if s.RouterSelf {
		_ = e.ipt("-t", "nat", "-N", outChain)
		_ = e.ipt("-t", "nat", "-F", outChain)
		for _, cidr := range bypass {
			_ = e.ipt("-t", "nat", "-A", outChain, "-d", cidr, "-j", "RETURN")
		}
		_ = e.ipt("-t", "nat", "-A", outChain, "-p", "tcp", "-j", "REDIRECT", "--to-ports", itoa(s.RedirPort))
		if err := e.ipt("-t", "nat", "-C", "OUTPUT", "-j", outChain); err != nil {
			_ = e.ipt("-t", "nat", "-I", "OUTPUT", "1", "-j", outChain)
		}
	} else {
		for i := 0; i < 5; i++ {
			if err := e.ipt("-t", "nat", "-D", "OUTPUT", "-j", outChain); err != nil {
				break
			}
		}
		_ = e.ipt("-t", "nat", "-F", outChain)
		_ = e.ipt("-t", "nat", "-X", outChain)
	}

	if err := e.applyIPv6(lanIf, s); err != nil {
		e.app.addLog("warning", "IPv6 转发规则应用失败："+err.Error())
	}

	e.mu.Lock()
	e.applied = true
	e.lastApply = time.Now().Unix()
	e.mu.Unlock()
	return nil
}

// applyIPv6 建立 IPv6 nat 转发链。mihomo 的 redir 监听 [::]:port，
// 但之前只给 IPv4 加了 REDIRECT；手机走 IPv6 时广告/代理会完全绕过。
func (e *Engine) applyIPv6(lanIf string, s Settings) error {
	if !ip6tablesAvailable() {
		return nil
	}
	_ = e.ip6t("-t", "nat", "-N", natChain6)
	_ = e.ip6t("-t", "nat", "-F", natChain6)

	bypass := []string{"::1/128", "fc00::/7", "fe80::/10", "ff00::/8"}
	if p := e.lanIPv6Prefix(lanIf); p != "" {
		bypass = append(bypass, p)
	}
	for _, cidr := range bypass {
		if err := e.ip6t("-t", "nat", "-A", natChain6, "-d", cidr, "-j", "RETURN"); err != nil {
			return err
		}
	}
	if err := e.ip6t("-t", "nat", "-A", natChain6, "-p", "tcp", "-j", "REDIRECT",
		"--to-ports", itoa(s.RedirPort)); err != nil {
		return err
	}
	for _, iface := range e.preroutingIfaces6(natChain6) {
		if iface != lanIf {
			_ = e.ip6t("-t", "nat", "-D", "PREROUTING", "-i", iface, "-j", natChain6)
		}
	}
	if err := e.ip6t("-t", "nat", "-C", "PREROUTING", "-i", lanIf, "-j", natChain6); err != nil {
		if err := e.ip6t("-t", "nat", "-I", "PREROUTING", "1", "-i", lanIf, "-j", natChain6); err != nil {
			return err
		}
	}

	// IPv6 QUIC 同样要阻断，否则 UDP/443 绕过 redir。
	if s.BlockQuic {
		if err := e.ip6t("-C", "FORWARD", "-p", "udp", "--dport", "443", "-j", "REJECT"); err != nil {
			_ = e.ip6t("-I", "FORWARD", "1", "-p", "udp", "--dport", "443", "-j", "REJECT")
		}
	} else {
		for i := 0; i < 5; i++ {
			if err := e.ip6t("-D", "FORWARD", "-p", "udp", "--dport", "443", "-j", "REJECT"); err != nil {
				break
			}
		}
	}

	// IPv6 TCP MSS 钳制。
	if err := e.ip6t("-t", "mangle", "-C", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN",
		"-j", "TCPMSS", "--clamp-mss-to-pmtu"); err != nil {
		_ = e.ip6t("-t", "mangle", "-A", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN",
			"-j", "TCPMSS", "--clamp-mss-to-pmtu")
	}

	if s.RouterSelf {
		_ = e.ip6t("-t", "nat", "-N", outChain6)
		_ = e.ip6t("-t", "nat", "-F", outChain6)
		for _, cidr := range bypass {
			_ = e.ip6t("-t", "nat", "-A", outChain6, "-d", cidr, "-j", "RETURN")
		}
		_ = e.ip6t("-t", "nat", "-A", outChain6, "-p", "tcp", "-j", "REDIRECT",
			"--to-ports", itoa(s.RedirPort))
		if err := e.ip6t("-t", "nat", "-C", "OUTPUT", "-j", outChain6); err != nil {
			_ = e.ip6t("-t", "nat", "-I", "OUTPUT", "1", "-j", outChain6)
		}
	} else {
		for i := 0; i < 5; i++ {
			if err := e.ip6t("-t", "nat", "-D", "OUTPUT", "-j", outChain6); err != nil {
				break
			}
		}
		_ = e.ip6t("-t", "nat", "-F", outChain6)
		_ = e.ip6t("-t", "nat", "-X", outChain6)
	}
	return nil
}

func (e *Engine) clearIPv6() {
	if !ip6tablesAvailable() {
		return
	}
	for _, iface := range e.preroutingIfaces6(natChain6) {
		_ = e.ip6t("-t", "nat", "-D", "PREROUTING", "-i", iface, "-j", natChain6)
	}
	for i := 0; i < 5; i++ {
		if err := e.ip6t("-t", "nat", "-D", "OUTPUT", "-j", outChain6); err != nil {
			break
		}
	}
	_ = e.ip6t("-t", "nat", "-F", natChain6)
	_ = e.ip6t("-t", "nat", "-X", natChain6)
	_ = e.ip6t("-t", "nat", "-F", outChain6)
	_ = e.ip6t("-t", "nat", "-X", outChain6)
	for i := 0; i < 5; i++ {
		if err := e.ip6t("-D", "FORWARD", "-p", "udp", "--dport", "443", "-j", "REJECT"); err != nil {
			break
		}
	}
	for i := 0; i < 3; i++ {
		if err := e.ip6t("-t", "mangle", "-D", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN",
			"-j", "TCPMSS", "--clamp-mss-to-pmtu"); err != nil {
			break
		}
	}
}

// ClearIptables 移除全部本插件规则。
func (e *Engine) ClearIptables() error {
	e.iptMu.Lock()
	defer e.iptMu.Unlock()

	if os.Getenv("MLCLASH_NO_IPTABLES") == "1" {
		e.mu.Lock()
		e.applied = false
		e.mu.Unlock()
		return nil
	}
	// 按实际存在的跳转逐个删除，避免只清理当前 lanIf、把历史接口的规则留下来。
	for _, iface := range e.preroutingIfaces(natChain) {
		_ = e.ipt("-t", "nat", "-D", "PREROUTING", "-i", iface, "-j", natChain)
	}
	for i := 0; i < 5; i++ {
		if err := e.ipt("-t", "nat", "-D", "OUTPUT", "-j", outChain); err != nil {
			break
		}
	}
	_ = e.ipt("-t", "nat", "-F", natChain)
	_ = e.ipt("-t", "nat", "-X", natChain)
	_ = e.ipt("-t", "nat", "-F", outChain)
	_ = e.ipt("-t", "nat", "-X", outChain)
	e.cleanupLegacyIptables()
	e.clearIPv6()
	_ = e.ipt("-D", "FORWARD", "-p", "udp", "--dport", "443", "-j", "REJECT")
	for i := 0; i < 3; i++ {
		if err := e.ipt("-t", "mangle", "-D", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN",
			"-j", "TCPMSS", "--clamp-mss-to-pmtu"); err != nil {
			break
		}
	}

	e.mu.Lock()
	e.applied = false
	e.mu.Unlock()
	return nil
}
