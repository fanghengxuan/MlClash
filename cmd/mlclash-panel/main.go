package main

import (
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const panelVersion = "3.2.2"

// panelPort 管理面板监听端口（插件安装脚本与 ASP 都按此端口访问）
const panelPort = 9380

//go:embed web
var webAssets embed.FS

type App struct {
	// 后台规则下载的等待组：方便测试等到异步任务真正结束，避免和临时目录清理赛跑
	bgTasks   sync.WaitGroup
	netInfo   netInfoCache
	reach     reachCache
	mu        sync.RWMutex
	dataDir   string
	settings  Settings
	subs      []Sub
	startedAt time.Time
	// 在 mu 内递增，包括保留旧错误语义的复合入口对内存所做的修改。
	settingsVersion   uint64
	subsVersion       uint64
	ruleSourceVersion uint64
	// Only subscription source changes and replacements advance these identities.
	subSourceClock    uint64
	subSourceVersions map[string]uint64

	session string // 与 PanelPassword 一起由 mu 保护

	mihomoPath string
	procRoot   string // tests may point /proc observations at a fixture
	engine     *Engine
	clash      *ClashClient
	hub        *Hub

	subMu     sync.Mutex // 串行化订阅的网络刷新
	kernelMu  sync.Mutex // 串行化内核替换/回滚
	geoMu     sync.Mutex // 串行化 geosite.dat 下载/校验
	antiAdMu  sync.Mutex // 串行化 anti-AD mrs 下载/校验
	kinfoMu   sync.Mutex // 缓存内核版本/SHA，避免每次请求都跑 mihomo -v
	kinfoKey  string
	kinfoInfo kernelInfo
	samples   *sampler
	logRing   *ringBuffer
	iptablesE string

	// 内核状态缓存：避免 /api/status 每 3 秒都去请求 /version 与 /configs。
	coreMu        sync.Mutex
	coreVersion   string
	coreVersionAt time.Time
	coreCfg       *CoreConfig
	coreCfgAt     time.Time
	memAt         time.Time
	memPID        int
	memMB         float64

	// 未启动内核时的节点预览缓存（按订阅与 provider 文件签名失效）。
	previewMu    sync.Mutex
	previewReady bool
	previewSig   string
	previewAt    time.Time
	previewData  []groupDTO

	// IP 质量探测缓存（120 秒）
	ipqMu   sync.Mutex
	ipqAt   time.Time
	ipqData *IPQuality

	// 节点出口质量（订阅更新后全量检测一次，持久化在 dataDir/quality.json）
	qualityMu           sync.Mutex
	quality             qualityStore
	qualityTimer        *time.Timer
	qualityBusy         bool
	qualityPending      bool
	evaluation          *evaluationRuntime
	evaluationProbeLock sync.Mutex
	evaluationSelection sync.Mutex
	qualityPortNum      int // initialized before serving requests

	// 定时重启的进度（持久化在 dataDir/restart.json）
	restartMu       sync.Mutex
	lastRestartAt   int64
	lastDailyDate   string
	restartCooldown time.Time

	// 测试注入内核启动/可达性控制；生产使用 engineKernelRuntime。
	kernelRuntimeOverride      kernelRuntime
	kernelTargetOverride       *engineTicket
	kernelInstallHooksOverride kernelInstallHooks
}

func main() {
	listen := flag.String("listen", envOr("MLCLASH_LISTEN", ":9380"), "监听地址，如 :9380")
	dataDir := flag.String("data", envOr("MLCLASH_DATA_DIR", ""), "数据目录")
	showVer := flag.Bool("v", false, "显示版本号")
	flag.Parse()

	if *showVer {
		fmt.Printf("MlClash panel %s (%s/%s)\n", panelVersion, runtime.GOOS, runtime.GOARCH)
		return
	}

	app := &App{startedAt: time.Now()}
	app.dataDir = resolveDataDir(*dataDir)
	app.mihomoPath = resolveMihomo()
	app.logRing = newRingBuffer(400)

	if err := os.MkdirAll(app.dataDir, 0o755); err != nil {
		log.Fatalf("创建数据目录失败: %v", err)
	}
	for _, d := range []string{"providers", "rules", "logs"} {
		_ = os.MkdirAll(filepath.Join(app.dataDir, d), 0o755)
	}
	if err := recoverAtomicTransactions(app.dataDir); err != nil {
		log.Fatalf("恢复原子文件事务失败: %v", err)
	}

	app.loadSettings()
	app.loadQualityPort()
	app.loadRestartState()
	app.loadSubs()
	app.loadQuality()
	if err := app.initEvaluation(time.Now()); err != nil {
		log.Printf("节点评估已停用：%v", err)
	}
	app.clash = NewClashClient(fmt.Sprintf("127.0.0.1:%d", app.settings.APIPort), app.settings.ClashSecret)
	app.engine = NewEngine(app)
	kernelRecoveryFailed := false
	if lock, err := acquireKernelFileLock(app.kernelLockPath()); err != nil {
		kernelRecoveryFailed = true
		log.Printf("跳过启动时内核事务恢复：%v", err)
	} else {
		recovered, recoverErr := app.recoverPendingKernelTransactionsLocked(app.kernelRuntimeOps())
		lock.release()
		if recoverErr != nil {
			kernelRecoveryFailed = true
			log.Printf("内核未决事务恢复失败：%v", recoverErr)
		} else if recovered {
			log.Printf("已恢复未决内核事务并验证旧内核")
		}
	}
	app.hub = NewHub(app)
	app.samples = newSampler(app)
	app.ensureRuleSet()
	bootTicket := app.engine.ticket()
	// 后台补齐 geosite.dat，启动构建遗漏的新资源可交给当前就绪代。
	app.ensureGeoSiteAsync(bootTicket)
	// 可选增强广告规则：仅在用户开启时后台补齐。
	if app.settings.AdBlock {
		app.ensureAntiAdAsync(bootTicket)
	}
	// GEOIP,CN 是可选开关，开启但数据库缺失时后台补齐。
	app.ensureGeoIPAsync(bootTicket)

	if err := app.engine.Prepare(); err != nil {
		log.Printf("引擎准备失败: %v", err)
	}

	// 自启：面板被 init.d 拉起时，若引擎此前处于启用状态则自动恢复
	panicLogDir = app.dataDir
	app.engine.startWatchdog()
	if !kernelRecoveryFailed && app.settings.AutoStart && engineWanted(app.dataDir) {
		safeGo("auto-start-engine", func() {
			if waitClosed(app.engine.stopWatch, 2*time.Second) {
				return
			}
			if _, err := app.engine.bootFor(bootTicket); err != nil {
				log.Printf("自动启动引擎失败: %v", err)
			}
		})
	}

	app.samples.Start()
	app.hub.Start()
	if app.evaluation != nil {
		safeLoop("node-evaluation", app.evaluationLoop)
	}
	safeLoop("rule-scheduler", app.ruleScheduler)
	safeLoop("restart-scheduler", app.restartScheduler)
	safeLoop("storage-janitor", app.storageJanitor)
	app.CleanupStorage()

	mux := http.NewServeMux()
	app.registerRoutes(mux)

	sub, err := fs.Sub(webAssets, "web")
	if err != nil {
		log.Fatalf("静态资源加载失败: %v", err)
	}
	// 静态资源：index 不缓存，其余每次校验（避免面板升级后前端仍旧缓存）
	staticFiles := http.FileServer(http.FS(sub))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
			w.Header().Set("Cache-Control", "no-store")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		staticFiles.ServeHTTP(w, r)
	}))

	srv := &http.Server{
		Addr:              *listen,
		Handler:           app.withAuth(mux),
		ReadHeaderTimeout: 10 * time.Second,
		// 96MB 内核上传在慢速内网下可能需要很久，给足 10 分钟。
		ReadTimeout:    10 * time.Minute,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
		// 不设置全局 WriteTimeout：SSE 是长连接，会被误杀。
	}

	go func() {
		log.Printf("MlClash panel %s 监听 %s，数据目录 %s", panelVersion, *listen, app.dataDir)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP 服务退出: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Print("收到退出信号，停止引擎…")
	// 保留 enabled 标记：面板被 ctl.sh restart 或系统服务拉起后要能自动恢复引擎。
	if err := app.engine.Shutdown(); err != nil {
		log.Printf("停止引擎失败: %v", err)
	}
}

// safeGo 跑一个一次性后台任务；panic 时记录堆栈但不让面板退出。
// 之前这些任务没有 recover，一个 panic 就会让整个面板消失（表现为 9380 直接连不上）。
func safeGo(name string, fn func()) {
	go runGuarded(name, fn)
}

// runGuarded 执行 fn 并吞掉 panic，返回是否发生过 panic。
func runGuarded(name string, fn func()) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			logPanic(name, r)
		}
	}()
	fn()
	return false
}

func logPanic(name string, r any) {
	buf := make([]byte, 1<<16)
	n := runtime.Stack(buf, false)
	msg := fmt.Sprintf("[%s] panic: %v\n%s", name, r, string(buf[:n]))
	log.Printf("%s", msg)
	if path := panicLogPath(); path != "" {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			fmt.Fprintf(f, "==== %s ====\n%s\n", time.Now().Format("2006-01-02 15:04:05"), msg)
			_ = f.Close()
		}
	}
}

// loopBackoffs 是常驻循环 panic/意外退出后的重启退避。
// 定位为变量便于测试缩短等待，生产路径不修改。
var loopBackoffs = []time.Duration{
	time.Second, 2 * time.Second, 5 * time.Second, 30 * time.Second, 60 * time.Second,
}

// safeLoop 跑一个常驻后台循环。循环 panic 或意外返回后按退避重启，
// 避免一个临时错误让流量/日志/调度任务永久停摆。
func safeLoop(name string, fn func()) {
	go safeLoopWithStop(name, fn, nil)
}

// safeLoopWithStop 与 safeLoop 相同，但可在测试中用 stop 结束重启循环。
func safeLoopWithStop(name string, fn func(), stop <-chan struct{}) {
	idx := 0
	for {
		started := time.Now()
		runGuarded(name, fn)

		if stop != nil {
			select {
			case <-stop:
				return
			default:
			}
		}

		// 长时间正常运行后退避复位，避免偶发 panic 后等 60 秒才恢复。
		if time.Since(started) >= 5*time.Minute {
			idx = 0
		}
		delay := time.Second
		if len(loopBackoffs) > 0 {
			if idx < len(loopBackoffs) {
				delay = loopBackoffs[idx]
			} else {
				delay = loopBackoffs[len(loopBackoffs)-1]
			}
		}

		if stop == nil {
			time.Sleep(delay)
		} else {
			t := time.NewTimer(delay)
			select {
			case <-stop:
				t.Stop()
				return
			case <-t.C:
			}
		}
		idx++
	}
}

var panicLogDir = ""

func panicLogPath() string {
	if panicLogDir == "" {
		return ""
	}
	return filepath.Join(panicLogDir, "logs", "panic.log")
}

func resolveDataDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv("MLCLASH_DATA_DIR"); v != "" {
		return v
	}
	if fi, err := os.Stat("/koolshare"); err == nil && fi.IsDir() {
		newDir := "/koolshare/mlclash"
		if fi, err := os.Stat(newDir); err == nil && fi.IsDir() {
			return newDir
		}
		// 兼容手动替换二进制、尚未执行安装脚本迁移的旧版本。
		if fi, err := os.Stat("/koolshare/mihomo"); err == nil && fi.IsDir() {
			return "/koolshare/mihomo"
		}
		return newDir
	}
	return "./data"
}

func resolveMihomo() string {
	if v := os.Getenv("MLCLASH_MIHOMO"); v != "" {
		return v
	}
	candidates := []string{
		"/koolshare/bin/mihomo",
		"./mihomo",
		"/opt/bin/mihomo",
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return "mihomo"
}

// engineWanted 读取引擎启用标记（安装/启动时写入）。
func engineWanted(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "enabled"))
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

func setEngineWanted(dir string, on bool) error {
	p := filepath.Join(dir, "enabled")
	if !on {
		err := os.Remove(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return syncDirectory(dir)
	}
	return writeFileAtomic(p, []byte("1"), 0o644)
}

// withAuth 面板密码鉴权；密码为空时全部放行（仅建议在内网使用）。
func (a *App) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.RLock()
		pwd := a.settings.PanelPassword
		session := a.session
		a.mu.RUnlock()
		if pwd == "" {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		// 防火墙钩子（nat-start）需要在没有面板密码的情况下即时重放规则；
		// 只允许本机回环调用，对外仍要求登录。
		if p == "/api/iptables/apply" && isLoopback(r.RemoteAddr) {
			next.ServeHTTP(w, r)
			return
		}
		if p == "/api/login" || p == "/api/status" || !strings.HasPrefix(p, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		if panelSessionAllowed(r, pwd, session) {
			next.ServeHTTP(w, r)
			return
		}
		writeErr(w, http.StatusUnauthorized, "未登录")
	})
}

func panelSessionAllowed(r *http.Request, password, session string) bool {
	if password == "" {
		return true
	}
	c, err := r.Cookie("mmp_token")
	return err == nil && c.Value != "" && c.Value == session
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (a *App) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("GET /api/settings", a.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", a.handlePutSettings)

	mux.HandleFunc("POST /api/engine/start", a.handleEngineStart)
	mux.HandleFunc("POST /api/engine/stop", a.handleEngineStop)
	mux.HandleFunc("POST /api/engine/restart", a.handleEngineRestart)
	mux.HandleFunc("POST /api/engine/reload", a.handleEngineReload)
	mux.HandleFunc("POST /api/config/reload", a.handleEngineReload)
	// 仅供本机防火墙钩子调用（withAuth 内单独放行回环地址）
	mux.HandleFunc("POST /api/iptables/apply", a.handleIptablesApply)

	mux.HandleFunc("GET /api/subs", a.handleListSubs)
	mux.HandleFunc("POST /api/subs", a.handleCreateSub)
	mux.HandleFunc("GET /api/subs/{id}", a.handleGetSub)
	mux.HandleFunc("PUT /api/subs/{id}", a.handleUpdateSub)
	mux.HandleFunc("DELETE /api/subs/{id}", a.handleDeleteSub)
	mux.HandleFunc("POST /api/subs/{id}/refresh", a.handleRefreshSub)
	mux.HandleFunc("POST /api/subs/refresh", a.handleRefreshAll)
	mux.HandleFunc("POST /api/subs/import", a.handleImportSub)
	mux.HandleFunc("GET /api/subs/{id}/raw", a.handleSubRaw)

	mux.HandleFunc("GET /api/evaluation", a.handleEvaluation)
	mux.HandleFunc("PUT /api/evaluation", a.handleEvaluation)
	mux.HandleFunc("POST /api/evaluation/throughput", a.handleEvaluationThroughput)
	mux.HandleFunc("GET /api/nodes", a.handleNodes)
	mux.HandleFunc("PUT /api/select", a.handleSelect)
	mux.HandleFunc("GET /api/delay", a.handleDelayOne)
	mux.HandleFunc("POST /api/delay", a.handleDelayBatch)

	mux.HandleFunc("GET /api/kernel", a.handleKernelInfo)
	mux.HandleFunc("POST /api/kernel/upload", a.handleKernelUpload)
	mux.HandleFunc("POST /api/kernel/rollback", a.handleKernelRollback)

	mux.HandleFunc("GET /api/rules", a.handleRules)
	mux.HandleFunc("GET /api/netinfo", a.handleNetInfo)
	mux.HandleFunc("GET /api/kernel/check", a.handleKernelCheck)
	mux.HandleFunc("POST /api/kernel/update", a.handleKernelUpdate)
	mux.HandleFunc("GET /api/backup", a.handleBackup)
	mux.HandleFunc("POST /api/restore", a.handleRestore)
	mux.HandleFunc("GET /api/storage", a.handleStorage)
	mux.HandleFunc("POST /api/storage/clean", a.handleStorageClean)
	mux.HandleFunc("GET /api/rules/set", a.handleRuleSetInfo)
	mux.HandleFunc("POST /api/rules/update", a.handleRuleSetUpdate)
	mux.HandleFunc("GET /api/connections", a.handleConnections)
	mux.HandleFunc("GET /api/service", a.handleService)
	mux.HandleFunc("GET /api/intranet", a.handleIntranet)
	mux.HandleFunc("GET /api/ipquality", a.handleIPQuality)
	mux.HandleFunc("GET /api/reachability", a.handleReachability)
	mux.HandleFunc("DELETE /api/connections", a.handleCloseAllConnections)
	mux.HandleFunc("DELETE /api/connections/{id}", a.handleCloseConnection)
	mux.HandleFunc("GET /api/progress", a.handleProgress)
	mux.HandleFunc("GET /api/logs/stream", a.handleLogs)
	mux.HandleFunc("GET /api/traffic/stream", a.handleTraffic)
}
