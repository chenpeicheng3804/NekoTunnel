// Package panel 实现 Web 面板后端 API。
package panel

import (
	"encoding/json"
	"net/http"
	"strconv"

	"nekotunnel/internal/tunnelconfig"
)

// ExitsProvider 提供出口池状态。
type ExitsProvider interface {
	List() []ExitInfo
}

// ExitControlProvider 提供出口的手动启用/禁用能力。
type ExitControlProvider interface {
	SetExitEnabled(id string, enabled bool) error
}

// ExitInfo 是面板展示的出口信息。
type ExitInfo struct {
	ID          string `json:"id"`
	Endpoint    string `json:"endpoint"`
	City        uint32 `json:"city"`
	Province    uint32 `json:"province"`
	Score       int    `json:"score"`
	Enabled     bool   `json:"enabled"`
	ActiveConns int64  `json:"active_conns"`
}

// StatsProvider 提供统计快照。
type StatsProvider interface {
	Snapshot() Stats
}

// Stats 是面板展示的统计。
type Stats struct {
	Requests uint64            `json:"requests"`
	Failures uint64            `json:"failures"`
	Active   int64             `json:"active"`
	Domains  map[string]uint64 `json:"domains"`
}

// StatusProvider 提供同步状态。
type StatusProvider interface {
	Version() uint64
	Connected() bool
}

// SyncProvider 允许面板手动触发一次同步（例如 neko-server 后启动后的重新连接）。
type SyncProvider interface {
	TriggerSync()
}

// AccessRules 是面板展示与编辑的访问控制规则。
//
// Whitelist 非空时只允许名单内客户端；Blacklist 优先于白名单；
// Bypass 是不走代理直连的目标域名/IP。三项均为 IP/CIDR 或域名字符串。
type AccessRules struct {
	Whitelist []string `json:"whitelist"`
	Blacklist []string `json:"blacklist"`
	Bypass    []string `json:"bypass"`
}

// AccessProvider 提供访问控制规则的读取与热更新。
//
// 由 access.Controller 实现：Get 返回当前规则快照，Update 校验并原子替换，
// 不重启进程即生效（RULES N7）。
type AccessProvider interface {
	GetAccessRules() AccessRules
	UpdateAccessRules(rules AccessRules) error
}

// LogEntry 是面板展示的一条运行日志。
type LogEntry struct {
	Time     string `json:"time"`
	Category string `json:"category"`
	Level    string `json:"level"`
	Message  string `json:"message"`
}

// LogProvider 提供运行日志的只读查询。
//
// category 取值 all/access/proxy/register，level 为 INFO/WARNING/ERROR 或空，
// keyword 为正文子串，limit 为最多返回条数。由适配器对接 runtimelog.Logger。
type LogProvider interface {
	Query(category, level, keyword string, limit int) []LogEntry
	Counts() map[string]int
}

// ProxyConfigProvider 提供代理运行配置的读取与热更新。
type ProxyConfigProvider interface {
	GetProxyConfig() tunnelconfig.Config
	UpdateProxyConfig(cfg tunnelconfig.Config) error
}

// Panel 持有依赖。
type Panel struct {
	// Panel 提供 Web 面板的后端 API。
	//
	// 依赖三个 Provider 接口取数，面板本身不访问 Redis/API，
	// 只做数据聚合与 JSON 输出。access 为可选（nil 时不暴露白名单 API）。
	exits       ExitsProvider
	stats       StatsProvider
	status      StatusProvider
	access      AccessProvider
	logs        LogProvider
	proxyConfig ProxyConfigProvider
	exitControl ExitControlProvider
	sync        SyncProvider
}

// New 创建 Panel。
func New(exits ExitsProvider, stats StatsProvider, status StatusProvider) *Panel {
	// New 创建 Panel。参数可传 nil，对应接口返回空数据。
	return &Panel{exits: exits, stats: stats, status: status}
}

// SetAccess 注入访问控制 Provider，使面板暴露白名单读写 API。
// 用 setter 而非改 New 签名，保持既有调用方兼容。
func (p *Panel) SetAccess(a AccessProvider) {
	p.access = a
}

// SetLogs 注入日志查询 Provider，使面板暴露运行日志 API。
// 用 setter 而非改 New 签名，保持既有调用方兼容。
func (p *Panel) SetLogs(l LogProvider) {
	p.logs = l
}

// SetProxyConfig 注入代理配置 Provider，使面板支持运行参数热更新。
func (p *Panel) SetProxyConfig(c ProxyConfigProvider) {
	p.proxyConfig = c
}

// SetExitControl 注入出口启停 Provider，使面板可手动禁用/启用出口。
func (p *Panel) SetExitControl(c ExitControlProvider) {
	p.exitControl = c
}

// SetSync 注入同步触发器，使面板支持手动重新连接。
func (p *Panel) SetSync(s SyncProvider) {
	p.sync = s
}

// Handler 返回面板 API handler。
func (p *Panel) Handler() http.Handler {
	// Handler 返回面板 API 路由：/api/panel/exits、/api/panel/stats、/api/panel/status，
	// 以及同步触发、白名单读写等可选接口（对应 Provider 注入后生效）。
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/panel/exits", p.getExits)
	mux.HandleFunc("POST /api/panel/exits/{id}/enabled", p.postExitEnabled)
	mux.HandleFunc("GET /api/panel/stats", p.getStats)
	mux.HandleFunc("GET /api/panel/status", p.getStatus)
	mux.HandleFunc("POST /api/panel/sync", p.postSync)
	mux.HandleFunc("GET /api/panel/access", p.getAccess)
	mux.HandleFunc("POST /api/panel/access", p.postAccess)
	mux.HandleFunc("GET /api/panel/logs", p.getLogs)
	mux.HandleFunc("GET /api/panel/proxy-config", p.getProxyConfig)
	mux.HandleFunc("POST /api/panel/proxy-config", p.postProxyConfig)
	return mux
}

// getAccess 返回当前访问控制规则；未注入 Provider 时返回空规则。
func (p *Panel) getAccess(w http.ResponseWriter, _ *http.Request) {
	rules := AccessRules{Whitelist: []string{}, Blacklist: []string{}, Bypass: []string{}}
	if p.access != nil {
		rules = p.access.GetAccessRules()
	}
	writeJSON(w, http.StatusOK, rules)
}

// postAccess 热更新访问控制规则；校验失败返回 400，未注入 Provider 返回 404。
func (p *Panel) postAccess(w http.ResponseWriter, r *http.Request) {
	if p.access == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "access control not enabled"})
		return
	}
	var rules AccessRules
	if err := json.NewDecoder(r.Body).Decode(&rules); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := p.access.UpdateAccessRules(rules); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p.access.GetAccessRules())
}

func (p *Panel) getExits(w http.ResponseWriter, r *http.Request) {
	var exits []ExitInfo
	if p.exits != nil {
		exits = p.exits.List()
	}
	if exits == nil {
		exits = []ExitInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": exits, "total": len(exits)})
}

// postExitEnabled 手动启用/禁用单个出口；未注入 Provider 时返回 404。
func (p *Panel) postExitEnabled(w http.ResponseWriter, r *http.Request) {
	if p.exitControl == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "exit control unavailable"})
		return
	}
	id := r.PathValue("id")
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enabled boolean required"})
		return
	}
	if err := p.exitControl.SetExitEnabled(id, *body.Enabled); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "enabled": *body.Enabled})
}

func (p *Panel) getStats(w http.ResponseWriter, r *http.Request) {
	stats := Stats{Domains: map[string]uint64{}}
	if p.stats != nil {
		stats = p.stats.Snapshot()
	}
	writeJSON(w, http.StatusOK, stats)
}

func (p *Panel) getStatus(w http.ResponseWriter, r *http.Request) {
	version := uint64(0)
	connected := false
	if p.status != nil {
		version = p.status.Version()
		connected = p.status.Connected()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": version, "connected": connected,
	})
}

// postSync 手动触发一次同步；未注入 Provider 时返回 404。
func (p *Panel) postSync(w http.ResponseWriter, _ *http.Request) {
	if p.sync == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sync not enabled"})
		return
	}
	p.sync.TriggerSync()
	writeJSON(w, http.StatusOK, map[string]any{"triggered": true})
}

// getLogs 返回按条件过滤的运行日志；未注入 Provider 时返回空列表。
func (p *Panel) getLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	items := []LogEntry{}
	if p.logs != nil {
		items = p.logs.Query(q.Get("category"), q.Get("level"), q.Get("q"), limit)
		if items == nil {
			items = []LogEntry{}
		}
	}
	counts := map[string]int{}
	if p.logs != nil {
		counts = p.logs.Counts()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": len(items), "counts": counts,
	})
}

// getProxyConfig 返回代理运行配置；未注入 Provider 时返回默认配置。
func (p *Panel) getProxyConfig(w http.ResponseWriter, _ *http.Request) {
	cfg := tunnelconfig.Config{}
	if p.proxyConfig != nil {
		cfg = p.proxyConfig.GetProxyConfig()
	}
	writeJSON(w, http.StatusOK, cfg)
}

// postProxyConfig 校验并热更新代理运行配置；校验失败返回 400。
func (p *Panel) postProxyConfig(w http.ResponseWriter, r *http.Request) {
	if p.proxyConfig == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy config not enabled"})
		return
	}
	var cfg tunnelconfig.Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := p.proxyConfig.UpdateProxyConfig(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p.proxyConfig.GetProxyConfig())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
