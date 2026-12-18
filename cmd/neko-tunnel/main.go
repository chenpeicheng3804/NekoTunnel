// Package main 实现隧道网关进程 neko-tunnel。
//
// 网关职责：
//  1. 在单一端口接受 HTTP / SOCKS5 代理请求（internal/proxy）；
//  2. 从本地出口池选出口转发流量，出口池由 API 增量拉取 + Redis Pub/Sub 通知
//     驱动同步（internal/sync），数据面选出口只读内存池（RULES N1）；
//  3. 提供 Web 管理面板（internal/panel）与访问统计（internal/stats）。
//
// 网关不注入 SM2 密钥，通过 X-Neko-Key（API Key）鉴权；基础配置编译期注入，
// 代理运行参数由面板管理并以 Redis 为真相源持久化。
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"nekotunnel/internal/access"
	"nekotunnel/internal/accessstore"
	"nekotunnel/internal/config"
	"nekotunnel/internal/exitstate"
	"nekotunnel/internal/panel"
	"nekotunnel/internal/pool"
	"nekotunnel/internal/proxy"
	"nekotunnel/internal/runtimelog"
	"nekotunnel/internal/stats"
	storepkg "nekotunnel/internal/store"
	syncpkg "nekotunnel/internal/sync"
	"nekotunnel/internal/tunnelconfig"
	"nekotunnel/internal/tunnelconfigstore"

	goredis "github.com/redis/go-redis/v9"
)

//go:embed web/*
var webFS embed.FS

// httpTimeout 是面板与代理服务的 HTTP 超时。
const httpTimeout = 15 * time.Second

// newNotifier 建立 Pub/Sub 版本通知源。
//
// cfg.PubSubEnabled 为 false 或 redis_addr 为空时返回 nil（仅靠轮询兜底）。
// 订阅账号只读且限定频道（RULES N4）；Redis 不可用不阻断网关启动，
// 因为同步器还有定时轮询，本地池可继续服务。
func newNotifier(ctx context.Context, cfg *config.Config) syncpkg.Notifier {
	if !cfg.PubSubEnabled || cfg.RedisAddr == "" {
		return nil
	}
	client := goredis.NewClient(&goredis.Options{
		Addr: cfg.RedisAddr, Username: cfg.RedisUsername, Password: cfg.RedisPassword,
	})
	st := storepkg.New(client, storepkg.Config{PubSubChannel: cfg.PubSubChannel})
	st.Subscribe(ctx)
	go func() {
		<-ctx.Done()
		_ = client.Close()
	}()
	return st
}

// newSyncer 组装同步器：API 客户端 + 可选通知 + 出口池。
func newSyncer(cfg *config.Config, p *pool.Pool, notifier syncpkg.Notifier) *syncpkg.Syncer {
	client := syncpkg.NewHTTPClient(cfg.APIURL, cfg.APIKey)
	return syncpkg.New(client, notifier, p, syncpkg.Config{
		PollInterval: cfg.PollInterval.Duration(),
	})
}

// accessRedisOptions 构造访问控制规则持久化专用的 Redis 连接参数。
//
// 账号必须与出口池 Pub/Sub 订阅账号（cfg.RedisUsername，通常为 tunnel_sub）分离：
// 规则存储需要 SET/PUBLISH 权限，而订阅账号按 RULES N4 只读，复用会导致
// "能读不能写"——Redis 里始终看不到 nekotunnel:tunnel:access:rules。
// 未单独配置可写账号时回退到 default 用户（密码优先取 AccessRedisPassword，
// 为空再取 RedisPassword），兼容仅使用 default 用户的部署；Addr/DB 与出口池共用。
func accessRedisOptions(cfg *config.Config) *goredis.Options {
	opts := &goredis.Options{Addr: cfg.RedisAddr, DB: cfg.RedisDB}
	if cfg.AccessRedisUsername != "" {
		opts.Username = cfg.AccessRedisUsername
		opts.Password = cfg.AccessRedisPassword
		return opts
	}
	opts.Password = cfg.AccessRedisPassword
	if opts.Password == "" {
		opts.Password = cfg.RedisPassword
	}
	return opts
}

// loadAccessRules 从 Redis 加载访问控制规则，返回最终规则与持久化 Store。
//
// 设计要点：
//   - Redis 是规则真相源：存在记录时用记录覆盖构建注入初值，重启后配置不丢失；
//   - 首次启动（Redis 无记录）把构建初值写入 Redis，作为其它实例的共享起点；
//   - 使用独立可写账号（access_redis_username/password），出口池订阅仍用只读 tunnel_sub；
//   - Redis 不可用（地址为空或连接失败）时退化为构建初值 + nil Store，
//     不阻断网关启动，与出口同步的"Redis 故障不阻断"策略一致（RULES N4）。
//
// 返回的客户端生命周期由调用方 ctx 管理：ctx 取消时关闭，避免泄漏。
func loadAccessRules(ctx context.Context, cfg *config.Config, buildRule access.Rule) (access.Rule, *accessstore.Store) {
	if cfg.RedisAddr == "" {
		return buildRule, nil
	}
	rc := goredis.NewClient(accessRedisOptions(cfg))
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err := rc.Ping(pingCtx).Err()
	cancel()
	if err != nil {
		log.Printf("access rules: redis unavailable (%v), use build-in rules without persistence", err)
		_ = rc.Close()
		return buildRule, nil
	}
	go func() {
		<-ctx.Done()
		_ = rc.Close()
	}()
	account := cfg.AccessRedisUsername
	if account == "" {
		account = "default"
	}
	log.Printf("access rules: redis %s account=%s (rules persistence)", cfg.RedisAddr, account)
	st := accessstore.New(rc, "", "")
	rule, ok, err := st.Load(ctx)
	if err != nil {
		// 读取失败（含 JSON 损坏）等同于无有效配置：用构建值兜底并写回修复真相源。
		log.Printf("access rules: load from redis failed (%v), rebuild from build-in rules", err)
		if saveErr := st.Save(ctx, buildRule); saveErr != nil {
			log.Printf("access rules: rebuild redis failed (%v), use build-in rules in memory only", saveErr)
		}
		return buildRule, st
	}
	if !ok {
		// 首次启动：把构建初值写入 Redis，作为多实例共享起点。
		if err := st.Save(ctx, buildRule); err != nil {
			log.Printf("access rules: init redis rules failed (%v), check access_redis_username/password has SET+PUBLISH on %s; use build-in rules", err, storepkg.KeyAccessRules)
			return buildRule, st
		}
		return buildRule, st
	}
	log.Printf("access rules: loaded from redis (whitelist=%d blacklist=%d bypass=%d)",
		len(rule.Whitelist), len(rule.Blacklist), len(rule.Bypass))
	return rule, st
}

// loadProxyConfig 从 Redis 加载代理运行配置，返回最终配置与持久化 Store。
//
// 与 loadAccessRules 同策略：Redis 有记录则覆盖构建初值（重启不丢失），
// 首次启动把构建初值写入 Redis 作为多实例共享起点；Redis 不可用时退化为
// 构建初值 + nil Store，不阻断网关启动。使用独立可写账号（access_redis_*）。
func loadProxyConfig(ctx context.Context, cfg *config.Config, buildCfg tunnelconfig.Config) (tunnelconfig.Config, *tunnelconfigstore.Store) {
	if cfg.RedisAddr == "" {
		return buildCfg, nil
	}
	rc := goredis.NewClient(accessRedisOptions(cfg))
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err := rc.Ping(pingCtx).Err()
	cancel()
	if err != nil {
		log.Printf("proxy config: redis unavailable (%v), use build-in config without persistence", err)
		_ = rc.Close()
		return buildCfg, nil
	}
	go func() {
		<-ctx.Done()
		_ = rc.Close()
	}()
	st := tunnelconfigstore.New(rc, "", "")
	loaded, ok, err := st.Load(ctx)
	if err != nil {
		// 读取失败（含 JSON 损坏）等同于无有效配置：用构建值兜底并写回修复真相源。
		log.Printf("proxy config: load from redis failed (%v), rebuild from build-in config", err)
		if saveErr := st.Save(ctx, buildCfg); saveErr != nil {
			log.Printf("proxy config: rebuild redis failed (%v), use build-in config in memory only", saveErr)
		}
		return buildCfg, st
	}
	if !ok {
		if err := st.Save(ctx, buildCfg); err != nil {
			log.Printf("proxy config: init redis failed (%v), check access_redis_username/password has SET+PUBLISH on %s", err, storepkg.KeyProxyConfig)
			return buildCfg, st
		}
		return buildCfg, st
	}
	if err := loaded.Validate(); err != nil {
		// Redis 里的配置取值非法同样视为无有效配置：用构建值覆盖修复。
		log.Printf("proxy config: persisted config invalid (%v), rebuild from build-in config", err)
		if saveErr := st.Save(ctx, buildCfg); saveErr != nil {
			log.Printf("proxy config: rebuild redis failed (%v), use build-in config in memory only", saveErr)
		}
		return buildCfg, st
	}
	log.Printf("proxy config: loaded from redis (mode=%s max_concurrent=%d)", loaded.SelectionMode, loaded.MaxConcurrent)
	return loaded, st
}

// loadExitDisabled 从 Redis 加载面板手动禁用的出口 ID 集合。
// Redis 不可用时返回 nil Store，手动启停退化为仅内存，不阻断启动（RULES C16/C17）。
func loadExitDisabled(ctx context.Context, cfg *config.Config) (*exitstate.Store, []string) {
	if cfg.RedisAddr == "" {
		return nil, nil
	}
	rc := goredis.NewClient(accessRedisOptions(cfg))
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err := rc.Ping(pingCtx).Err()
	cancel()
	if err != nil {
		log.Printf("exit state: redis unavailable (%v), manual disable not persisted", err)
		_ = rc.Close()
		return nil, nil
	}
	go func() {
		<-ctx.Done()
		_ = rc.Close()
	}()
	st := exitstate.New(rc, "", "")
	ids, err := st.Load(ctx)
	if err != nil {
		log.Printf("exit state: load from redis failed (%v), ignore persisted disables", err)
		return st, nil
	}
	log.Printf("exit state: loaded %d disabled exits from redis", len(ids))
	return st, ids
}

// newPanelHandler 组装面板 handler：API + 嵌入的前端静态资源。
//
// 静态资源来自 embed.FS；/api/ 优先走后端 API，其余路径尝试静态文件，
// 找不到时回退到 index.html，支持前端单页应用的路径路由。
func newPanelHandler(p *panel.Panel) (http.Handler, error) {
	mux := http.NewServeMux()
	mux.Handle("/api/", p.Handler())
	dist, err := fs.Sub(webFS, "web")
	if err != nil {
		return nil, fmt.Errorf("open embedded web: %w", err)
	}
	fileServer := http.FileServer(http.FS(dist))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if _, err := fs.Stat(dist, trimLeadingSlash(r.URL.Path)); err != nil && !isDirPath(r.URL.Path) {
			r.URL.Path = "/"
		}
		fileServer.ServeHTTP(w, r)
	})
	return mux, nil
}

// trimLeadingSlash 去掉路径前导 "/"，用于 fs.Stat。
func trimLeadingSlash(p string) string {
	for len(p) > 0 && p[0] == '/' {
		p = p[1:]
	}
	return p
}

// isDirPath 判断路径是否为目录请求（以 "/" 结尾）。
func isDirPath(p string) bool { return len(p) > 0 && p[len(p)-1] == '/' }

// run 是 tunnel 的可测试入口：加载配置 → 出口池 → 同步器 → 代理与面板 → 优雅关闭。
//
// 参数：
//   - cfgJSON：注入的网关配置 JSON；
//   - proxyAddr / panelAddr：监听地址（测试可传 ":0"）；
//   - syncClient：替换 API 客户端（nil 时用真实 HTTP 客户端）；
//   - ready：就绪回调，可为 nil。
//
// 首次全量同步失败时返回错误（无出口无法服务）；之后 API 不可用保留本地池继续服务。
func run(cfgJSON, proxyAddr, panelAddr string, syncClient syncpkg.Client, ready func()) error {
	cfg, err := config.LoadWithBuildInfo(cfgJSON, BuildVersion, BuildTime, config.RoleTunnel)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if proxyAddr != "" {
		cfg.ListenAddr = proxyAddr
	}
	if panelAddr != "" {
		cfg.PanelAddr = panelAddr
	}

	// ctx 提前创建：访问控制规则从 Redis 加载需要它，同时管理后续所有后台协程。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	buildRule := access.Rule{
		Whitelist: cfg.Whitelist, Blacklist: cfg.BlacklistCIDR, Bypass: cfg.Bypass,
	}
	accessRule, accessStore := loadAccessRules(ctx, cfg, buildRule)
	ctl, err := access.New(cfg.ProxyUser, cfg.ProxyPassword, accessRule)
	if err != nil {
		return fmt.Errorf("create access controller: %w", err)
	}
	// 三类结构化运行日志：访问/代理/注册。日志目录由构建配置指定，默认 logs。
	// 日志管道异步落盘，Close 保证退出前刷盘；失败时终止启动而非静默丢日志。
	runtimeLogger, err := runtimelog.New(cfg.LogDir)
	if err != nil {
		return fmt.Errorf("create runtime log: %w", err)
	}
	defer runtimeLogger.Close()
	runtimeLogger.Proxy(runtimelog.ProxyEvent{Level: "INFO", Message: "[启动] neko-tunnel 运行日志已初始化"})
	collector := stats.New(nil, 0, 0)
	defer collector.Close()
	// 运行期代理配置：Redis 为真相源，面板改动持久化并广播，重启不丢失。
	proxyCfg, proxyConfigStore := loadProxyConfig(ctx, cfg, tunnelconfig.Default(cfg.APIURL, cfg.ProxyUser, cfg.ProxyPassword))
	runtimeCfg := tunnelconfig.New(proxyCfg)
	// 出口池容量由服务端 max_exits 控制；网关侧仅设最小就绪数以触发扩容观测。
	exitPool := pool.New(pool.Config{MinReady: 1})
	exitPool.SetRuntimeConfig(runtimeCfg)
	defer exitPool.Close()
	// 出口手动禁用状态从 Redis 恢复，先于首次同步应用，避免被同步的出口短暂启用。
	disabledStore, disabledIDs := loadExitDisabled(ctx, cfg)
	if len(disabledIDs) > 0 {
		exitPool.ApplyDisabled(disabledIDs)
	}

	notifier := newNotifier(ctx, cfg)
	syncer := newSyncer(cfg, exitPool, notifier)
	if syncClient != nil {
		syncer = syncpkg.New(syncClient, notifier, exitPool, syncpkg.Config{
			PollInterval: cfg.PollInterval.Duration(),
		})
	}
	if err := syncer.Start(ctx); err != nil {
		return fmt.Errorf("initial sync: %w", err)
	}
	defer syncer.Close()
	connected := newAtomicBool()
	connected.Store(true)

	dialer := &exitDialer{pool: exitPool, access: ctl, collector: collector, logger: runtimeLogger}
	proxyServer, err := proxy.New(proxy.Config{
		Addr: cfg.ListenAddr, User: cfg.ProxyUser, Password: cfg.ProxyPassword,
		Dialer: dialer,
		OnConnect: func(_, _, clientIP string) error {
			// 第一段准入只校验黑名单（CheckIP 不再用白名单拒绝名单外 IP）；
			// 名单外 IP 仍可接入，由下面的账号密码认证把关。目标绕过在 exitDialer.Dial 执行。
			return ctl.CheckIP(clientIP)
		},
		AuthBypass: func(clientIP string) bool {
			// 白名单只作第一段免密：命中则跳过账号密码；名单外/空名单仍需凭证。
			return !ctl.AuthRequired(clientIP)
		},
		OnResult: func(r proxy.Result) {
			// 每次请求收口写入访问日志；Upstream 由 exitDialer 经 context 回填。
			runtimeLogger.Access(runtimelog.AccessRecord{
				ClientIP: r.ClientIP, Upstream: r.Upstream, Target: r.Target,
				Method: r.Method, Duration: r.Duration, Status: r.Status,
				Success: r.Success, Reason: r.Reason,
			})
		},
		// 每次接入读取当前并发上限，面板改动立即生效。
		Concurrency: func() int { return runtimeCfg.Get().MaxConcurrent },
	})
	if err != nil {
		return fmt.Errorf("create proxy: %w", err)
	}
	if err := proxyServer.Start(); err != nil {
		return fmt.Errorf("start proxy: %w", err)
	}
	defer proxyServer.Close()

	p := panel.New(
		&exitProvider{pool: exitPool},
		&statsProvider{collector: collector},
		&statusProvider{syncer: syncer, connected: connected},
	)
	// 注入访问控制 Provider，使面板支持白名单/黑名单/绕过名单的运行时热更新，写操作持久化到 Redis。
	p.SetAccess(&accessProvider{ctl: ctl, store: accessStore})
	// 注入日志 Provider，使面板可查询 access/proxy/register 三类运行日志（只读尾部）。
	p.SetLogs(&logProvider{logger: runtimeLogger})
	// 注入代理运行配置 Provider，使面板可热更新来源/轮换/检测/并发参数并写回 Redis。
	p.SetProxyConfig(&proxyConfigProvider{store: runtimeCfg, persistent: proxyConfigStore})
	// 注入出口启停 Provider：面板手动禁用/启用写 Redis 真相源。
	p.SetExitControl(&exitControlProvider{pool: exitPool, state: disabledStore})
	// 多实例同步：任一实例经面板改规则后广播到 Redis，所有实例订阅后重载内存规则；
	// 30s 定时重载兜底 Pub/Sub 丢消息，保证最终一致。
	if accessStore != nil {
		go accessStore.Watch(ctx, 30*time.Second, func(rule access.Rule) {
			if err := ctl.UpdateRule(rule); err != nil {
				log.Printf("access rules: apply watched rule failed: %v", err)
			} else {
				log.Printf("access rules: reloaded from redis broadcast")
			}
		})
	}
	// 出口禁用状态多实例同步：订阅广播并 30s 定时兜底。
	if disabledStore != nil {
		go disabledStore.Watch(ctx, 30*time.Second, func(ids []string) {
			exitPool.ApplyDisabled(ids)
		})
	}
	// 多实例同步：任一实例经面板改配置后写 Redis 并广播，所有实例订阅后重载内存配置；
	// 30s 定时重载兜底 Pub/Sub 丢消息。
	if proxyConfigStore != nil {
		go proxyConfigStore.Watch(ctx, 30*time.Second, func(c tunnelconfig.Config) {
			if err := runtimeCfg.Update(c); err != nil {
				log.Printf("proxy config: apply watched config failed: %v", err)
			} else {
				log.Printf("proxy config: reloaded from redis broadcast")
			}
		})
	}
	handler, err := newPanelHandler(p)
	if err != nil {
		return err
	}
	panelSrv := &http.Server{Addr: cfg.PanelAddr, Handler: handler, ReadHeaderTimeout: httpTimeout}
	panelErr := make(chan error, 1)
	go func() {
		if err := panelSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			panelErr <- err
		}
	}()

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sig)
		select {
		case <-sig:
			cancel()
		case <-ctx.Done():
		}
	}()
	if ready != nil {
		ready()
	}
	log.Printf("tunnel proxy on %s, panel on %s", proxyServer.Addr(), cfg.PanelAddr)

	select {
	case err := <-panelErr:
		return fmt.Errorf("panel serve: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, shutCancel := context.WithTimeout(context.Background(), httpTimeout)
	defer shutCancel()
	if err := panelSrv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown panel: %w", err)
	}
	return nil
}

// main 是进程入口：注入配置 → run → 失败以非零码退出。
func main() {
	if err := run(BuildConfigJSON, "", "", nil, nil); err != nil {
		log.Fatalf("neko-tunnel: %v", err)
	}
}
