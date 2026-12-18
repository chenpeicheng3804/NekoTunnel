// Package main 实现中心节点进程 neko-server。
//
// 中心节点职责：
//  1. 默认运行内嵌 frps（可用 NEKO_FRP_EMBEDDED=false 关闭后改用独立 frps）；
//  2. 提供注册中心：节点注册、心跳续期、60 秒超时清理与端口回收（internal/registry）；
//  3. 以 Redis 为唯一真相源维护代理目录（internal/store），对外提供 API v1（internal/api）。
//
// API 无状态，可多实例部署；每个实例通过 instance_id 区分。
// 业务配置由 nekotool 编译期注入，运行时不读配置文件；例外是
// NEKO_FRP_TOKEN / NEKO_FRP_PUBLIC_ADDR / NEKO_FRP_BIND_PORT 可在每个 server 节点启动时覆盖 frps token、对外地址与监听端口（RULES C1/C14）。
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"nekotunnel/internal/api"
	"nekotunnel/internal/config"
	"nekotunnel/internal/frp"
	"nekotunnel/internal/registry"
	"nekotunnel/internal/runtimelog"
	"nekotunnel/internal/store"

	goredis "github.com/redis/go-redis/v9"
)

const (
	// httpTimeout 是 HTTP Server 读写超时，保护慢客户端不长期占用连接。
	httpTimeout = 15 * time.Second
	// portReconcileInterval 是端口池对账间隔，用于清理无存活节点的残留端口。
	portReconcileInterval = 10 * time.Second
	// portReconcileTimeout 是单次对账的 Redis 操作超时。
	portReconcileTimeout = 3 * time.Second
	// frpsNodeTTL 是 frps 节点在 Redis 中的在线窗口，超过未续期即视为下线。
	frpsNodeTTL = 30 * time.Second
	// frpsRenewInterval 是 frps 节点续期间隔，须小于 frpsNodeTTL。
	frpsRenewInterval = 10 * time.Second
	// defaultInstanceIDPlaceholder 是历史配置模板中的占位值。
	// 保留该值会令多实例争用同一端口池，因此解析时视作未设置并自动派生。
	defaultInstanceIDPlaceholder = "server-1"
)

// embeddedFRPEnabled 返回是否启用进程内 frps。
//
// 默认启用；设置 NEKO_FRP_EMBEDDED=false/0/off 时关闭，适用于外部 frps
// 或调试场景。多 server 模式下每个实例默认各自启用一套独立 frps。
func embeddedFRPEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("NEKO_FRP_EMBEDDED")))
	return v == "" || v == "1" || v == "true" || v == "yes" || v == "on"
}

// frpInfo 构造下发给客户端的 frps 连接信息。
//
// 键名与客户端 registerResult 对齐：server_addr/server_port/token/frp_public_addr。
// 地址为运行时解析的 rt.PublicAddr（环境变量覆盖值、配置注入值或探测到的网卡 IP，不含端口），
// 端口为 rt.BindPort（环境变量覆盖值或配置注入值），token 为 rt.Token；
// 客户端据此直连 frps 而不经 nginx（RULES N5）。
func frpInfo(rt *frpRuntime) map[string]any {
	return map[string]any{
		"server_addr":     rt.PublicAddr,
		"server_port":     rt.BindPort,
		"token":           rt.Token,
		"frp_public_addr": rt.PublicAddr,
		"tls":             true,
		"protocol":        "tcp",
	}
}

// validateConfig 做 frp 配置的额外校验。
//
// config.Load 已校验必填项，这里用运行时解析的 token 与端口进一步校验
// frps 监听端口与远程端口范围合法，避免启动后分配端口时才失败。
func validateConfig(cfg *config.Config, rt *frpRuntime) error {
	sc := frp.ServerConfig{
		Common: frp.CommonConfig{
			BindAddr: cfg.FRPBindAddr,
			BindPort: rt.BindPort,
			Token:    rt.Token,
		},
		PortRange:  cfg.RemotePortRange,
		PublicAddr: rt.PublicAddr,
	}
	if err := frp.ValidateServer(sc); err != nil {
		return fmt.Errorf("validate frps config: %w", err)
	}
	return nil
}

// resolveInstanceID 返回 frps 实例标识，供 frps 注册表与端口池隔离使用。
//
// 优先级：
//  1. 运行时 NEKO_INSTANCE_ID（多实例共用二进制时显式指定，最可靠）；
//  2. 构建注入的 instance_id，但排除模板占位值 server-1（见下方说明）；
//  3. 基于 (PublicAddr, BindPort) 派生的确定性 ID。
//
// 为什么不用每次启动的随机 ID：instance_id 是端口池与节点归属的键，
// 重启后若变化，旧端口池将没有对账进程清理、节点归属也会错乱。
// 基于 frps 端点派生的 ID 在同一实例重启后保持稳定，不同实例天然不同，
// 无需手配即可避免多 server 互相覆盖注册键（RULES N9）。
//
// 模板历史默认值 server-1 会被当作"未设置"处理：多实例若都保留它就会
// 争用同一注册表键与端口池，与自动唯一的目标冲突；显式设置的同名值
// 应改用 NEKO_INSTANCE_ID，语义更清晰。
func resolveInstanceID(cfg *config.Config, rt *frpRuntime) string {
	if v := strings.TrimSpace(os.Getenv("NEKO_INSTANCE_ID")); v != "" {
		return v
	}
	if v := strings.TrimSpace(cfg.InstanceID); v != "" && v != defaultInstanceIDPlaceholder {
		return v
	}
	seed := rt.PublicAddr + ":" + strconv.Itoa(rt.BindPort)
	sum := sha256.Sum256([]byte(seed))
	return "frps-" + hex.EncodeToString(sum[:6])
}

// run 是 server 的可测试入口：加载配置 → 连接 Redis → 组装 registry/store/backend → 启动 HTTP。
//
// 参数：
//   - cfgJSON：注入的服务端配置 JSON；
//   - addr：HTTP 监听地址（测试可传 ":0" 随机端口）；
//   - redisClient：Redis 客户端（nil 时按配置连接；测试注入 miniredis 客户端）；
//   - ready：服务就绪后回调（用于测试同步观察启动完成），可为 nil。
//
// 优雅关闭：收到 SIGINT/SIGTERM 或 ctx 取消时 Shutdown HTTP、关闭 registry 与 Redis。
func run(cfgJSON, addr string, redisClient goredis.UniversalClient, ready func()) error {
	cfg, err := config.LoadWithBuildInfo(cfgJSON, BuildVersion, BuildTime, config.RoleServer)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	// 运行时解析 frps token、对外地址与监听端口；地址和端口均按环境变量优先取值。
	rt, err := resolveFRPRuntime(cfg)
	if err != nil {
		return fmt.Errorf("resolve frp runtime: %w", err)
	}
	// 自动 instance_id 依赖已解析的地址与端口，必须在 rt 之后解析。
	instanceID := resolveInstanceID(cfg, rt)
	log.Printf("frps runtime: instance_id=%s public_addr=%s port=%d public_addr_source=%s bind_port_source=%s token_source=%s",
		instanceID, rt.PublicAddr, rt.BindPort, publicAddrSource(cfg), bindPortSource(), tokenSource(cfg))
	if err := validateConfig(cfg, rt); err != nil {
		return err
	}
	if embeddedFRPEnabled() {
		frpSrv, err := frp.NewTunnelServer(frp.ServerConfig{
			Common: frp.CommonConfig{
				BindAddr: cfg.FRPBindAddr,
				BindPort: rt.BindPort,
				Token:    rt.Token,
				TLS:      true,
				Protocol: "tcp",
			},
			PortRange:  cfg.RemotePortRange,
			PublicAddr: rt.PublicAddr,
		})
		if err != nil {
			return fmt.Errorf("create embedded frps: %w", err)
		}
		if err := frpSrv.Start(); err != nil {
			return fmt.Errorf("start embedded frps: %w", err)
		}
		defer frpSrv.Close()
		log.Printf("embedded frps listening on %s, public %s:%d",
			frpSrv.Addr(), rt.PublicAddr, rt.BindPort)
	} else {
		log.Printf("embedded frps disabled by NEKO_FRP_EMBEDDED")
	}
	if redisClient == nil {
		rc, err := store.NewRedisClient(store.Config{
			RedisAddr: cfg.RedisAddr, RedisPassword: cfg.RedisPassword, RedisDB: cfg.RedisDB,
		})
		if err != nil {
			return fmt.Errorf("connect redis: %w", err)
		}
		redisClient = rc
	}
	client, ok := redisClient.(*goredis.Client)
	if !ok {
		return fmt.Errorf("redis client must be *goredis.Client, got %T", redisClient)
	}
	defer client.Close()

	st := store.New(client, store.Config{
		RedisAddr:     cfg.RedisAddr,
		RedisPassword: cfg.RedisPassword,
		RedisDB:       cfg.RedisDB,
		CacheTTL:      cfg.CacheTTL.Duration(),
		PubSubChannel: cfg.PubSubChannel,
	})
	nodes := newRedisNodeStore(client, instanceID)
	minPort, maxPort, err := frp.ParsePortRange(cfg.RemotePortRange)
	if err != nil {
		return err
	}
	// 本 server 自带 frps 的注册信息；即使内嵌 frps 关闭（外部 frps），
	// 仍以其连接信息参与注册表，使单 API 入口能统一选择与下发。
	defaultFRPS := FRPSNode{
		InstanceID:   instanceID,
		ServerAddr:   rt.PublicAddr,
		ServerPort:   rt.BindPort,
		Token:        rt.Token,
		PublicAddr:   rt.PublicAddr,
		TLS:          true,
		Protocol:     "tcp",
		PortMin:      minPort,
		PortMax:      maxPort,
		RegisteredAt: time.Now().Unix(),
	}
	frpsReg := newFRPSStore(client)
	reg := registry.New(nodes, cfg.HeartbeatTimeout.Duration(), registry.PortRange{Min: minPort, Max: maxPort})
	defer reg.Close()

	be := newBackend(reg, nodes, instanceID, st, cfg.ProxyTTL.Duration(), frpInfo(rt), rt.PublicAddr, frpsReg, defaultFRPS)
	// 注册日志：节点注册/注销/心跳异常的生命周期事件落盘（成功心跳不记，避免海量流水）。
	regLogger, err := runtimelog.New(cfg.LogDir)
	if err != nil {
		return fmt.Errorf("create runtime log: %w", err)
	}
	defer regLogger.Close()
	be.setLogger(regLogger)
	// 节点过期时删除对应代理记录，使网关增量同步及时摘除（RULES H3/H6）。
	reg.OnExpire(func(n registry.Node) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := st.Delete(ctx, n.ID); err != nil {
			log.Printf("expire: delete proxy %s: %v", n.ID, err)
		}
	})

	a, err := api.New(be, api.AuthKeys{Private: cfg.SM2PrivateKey, Public: cfg.SM2PublicKey}, cfg.AdminToken, cfg.APIKey, cfg.TrustedProxies)
	if err != nil {
		return fmt.Errorf("create api: %w", err)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           a.Handler(),
		ReadHeaderTimeout: httpTimeout,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 把本 server 的 frps 注册到 Redis 并周期续期；单 API 入口据此按负载
	// 选择目标 frps。进程退出或崩溃后记录随 TTL 过期，自动从候选集移除。
	go func() {
		registerSelf := func() {
			c, cancel := context.WithTimeout(ctx, portReconcileTimeout)
			defer cancel()
			if err := frpsReg.Register(c, defaultFRPS, frpsNodeTTL); err != nil {
				log.Printf("register frps node: %v", err)
			}
		}
		registerSelf()
		t := time.NewTicker(frpsRenewInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				registerSelf()
			}
		}
	}()

	// 启动即清理历史残留端口，并周期性对账；进程重启、多实例或节点记录
	// 先于时间轮过期时，端口集合也需要按 Redis 中的存活节点自动收敛。
	go func() {
		reconcile := func() {
			c, cancel := context.WithTimeout(ctx, portReconcileTimeout)
			defer cancel()
			removed, deletedKeys, err := nodes.ReconcilePorts(c)
			if err != nil {
				log.Printf("reconcile port pool: %v", err)
				return
			}
			if removed > 0 || deletedKeys > 0 {
				log.Printf("reconcile port pool: removed %d stale ports, deleted %d empty pool keys", removed, deletedKeys)
			}
		}
		reconcile()
		t := time.NewTicker(portReconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				reconcile()
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	if ready != nil {
		ready()
	}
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

	select {
	case err := <-errCh:
		return fmt.Errorf("http serve: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, shutCancel := context.WithTimeout(context.Background(), httpTimeout)
	defer shutCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown http: %w", err)
	}
	// 优雅退出时主动注销 frps 节点，避免注册表中短暂残留下线实例。
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), portReconcileTimeout)
	defer cleanupCancel()
	if err := frpsReg.Delete(cleanupCtx, instanceID); err != nil {
		log.Printf("deregister frps node: %v", err)
	}
	return nil
}

// main 是进程入口：注入配置 → run → 失败以非零码退出。
func main() {
	if err := run(BuildConfigJSON, ":8080", nil, nil); err != nil {
		log.Fatalf("neko-server: %v", err)
	}
}

// unusedGoredis 确保 goredis 包被引用（UniversalClient 用于参数类型）。
var _ goredis.UniversalClient
