// 本文件实现 API v1 各资源接口。
package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nekotunnel/internal/crypto"
	"nekotunnel/internal/registry"
	"nekotunnel/internal/store"
)

// Backend 是 handlers 依赖的业务接口。
type Backend interface {
	Register(ctx context.Context, n registry.Node) (registry.Node, bool, error)
	Heartbeat(ctx context.Context, id string, stats registry.NodeStats) error
	Deregister(ctx context.Context, id string) error
	DeregisterByIP(ctx context.Context, ip string) error
	NodeByID(ctx context.Context, id string) (registry.Node, error)
	ListNodes(ctx context.Context) ([]registry.Node, error)
	ListProxies(ctx context.Context, city, province uint32, protocol string) ([]store.Proxy, error)
	ProxyByID(ctx context.Context, id string) (store.Proxy, error)
	Version(ctx context.Context) (uint64, error)
	Feedback(ctx context.Context, id string, result, reason string) error
	Cleanup(ctx context.Context) (string, error)
	FRPInfo() map[string]any
	// FRPInfoFor 返回节点实际归属 frps 的连接信息，供注册响应下发。
	FRPInfoFor(ctx context.Context, n registry.Node) (map[string]any, error)
}

// API 持有配置与依赖。
type API struct {
	backend        Backend
	privateKey     *sm2PrivateKey
	adminToken     string
	apiKey         string
	authKeys       AuthKeys
	trustedProxies []*net.IPNet
}

// AuthKeys 保存 SM2 密钥。
type AuthKeys struct {
	Private string
	Public  string
}

// New 创建 API。trustedProxies 为可信反向代理 CIDR/IP，多个值用逗号或空白分隔。
func New(b Backend, keys AuthKeys, adminToken, apiKey, trustedProxies string) (*API, error) {
	nets, err := parseTrustedProxies(trustedProxies)
	if err != nil {
		return nil, err
	}
	a := &API{backend: b, authKeys: keys, adminToken: adminToken, apiKey: apiKey, trustedProxies: nets}
	if keys.Private != "" {
		priv, err := crypto.ParsePrivateKey(keys.Private)
		if err != nil {
			return nil, fmt.Errorf("parse private key: %w", err)
		}
		a.privateKey = &sm2PrivateKey{key: priv}
	}
	return a, nil
}

// parseTrustedProxies 解析可信代理列表；裸 IP 按 32/128 位掩码处理。
func parseTrustedProxies(s string) ([]*net.IPNet, error) {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	nets := make([]*net.IPNet, 0, len(parts))
	for _, part := range parts {
		cidr := part
		if !strings.Contains(cidr, "/") {
			ip := net.ParseIP(cidr)
			if ip == nil {
				return nil, fmt.Errorf("invalid trusted_proxies entry %q", part)
			}
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			cidr = fmt.Sprintf("%s/%d", cidr, bits)
		}
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted_proxies CIDR %q: %w", part, err)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

// Handler 返回 HTTP handler。
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	// 节点 API
	mux.HandleFunc("POST /api/v1/nodes/register", a.register)
	mux.HandleFunc("POST /api/v1/nodes/{id}/heartbeat", a.heartbeat)
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", a.deregister)
	mux.HandleFunc("GET /api/v1/nodes/config", a.nodeConfig)
	// 代理与出口池
	mux.HandleFunc("GET /api/v1/proxies", a.listProxies)
	mux.HandleFunc("GET /api/v1/proxies/{id}", a.getProxy)
	mux.HandleFunc("POST /api/v1/proxies/{id}/feedback", a.feedback)
	mux.HandleFunc("GET /api/v1/pool/changes", a.poolChanges)
	mux.HandleFunc("GET /api/v1/pool/snapshot", a.poolSnapshot)
	// 管理
	mux.HandleFunc("GET /api/v1/admin/nodes", a.adminNodes)
	mux.HandleFunc("GET /api/v1/admin/stats", a.adminStats)
	mux.HandleFunc("GET /api/v1/admin/stats/proxy-map", a.adminProxyMap)
	mux.HandleFunc("POST /api/v1/admin/proxies/cleanup", a.adminCleanup)
	// 运维
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /readyz", a.ready)
	mux.HandleFunc("GET /api/v1/system/info", a.systemInfo)
	mux.HandleFunc("GET /api/v1/system/myip", a.myip)
	return mux
}

func (a *API) authAdmin(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	return strings.HasPrefix(auth, "Bearer ") && strings.TrimPrefix(auth, "Bearer ") == a.adminToken
}

func (a *API) authGateway(r *http.Request) bool {
	return r.Header.Get("X-Neko-Key") != "" && r.Header.Get("X-Neko-Key") == a.apiKey
}

// clientIP 返回请求方 IP：仅当 TCP 对端是可信反向代理时才采信代理头，
// 否则一律使用 RemoteAddr，防止客户端伪造 X-Real-IP / X-Forwarded-For。
//
// 直连部署（无 nginx）不会带代理头，此时读 RemoteAddr，
// 否则 /myip 返回空串、注册因 export_ip 为空失败。
func (a *API) clientIP(r *http.Request) string {
	remote := remoteIP(r)
	if a.isTrustedProxy(remote) {
		if ip := validHeaderIP(r.Header.Get("X-Real-IP")); ip != "" {
			return ip
		}
		if ip := validHeaderIP(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); ip != "" {
			return ip
		}
	}
	return remote
}

func (a *API) isTrustedProxy(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, n := range a.trustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func validHeaderIP(s string) string {
	s = strings.TrimSpace(s)
	if net.ParseIP(s) == nil {
		return ""
	}
	return s
}

func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (a *API) decodeEnvelope(r *http.Request, out any) error {
	if a.privateKey == nil {
		return errors.New("sm2 private key not configured")
	}
	var env crypto.Envelope
	if err := jsonDecode(r, &env); err != nil {
		return err
	}
	// 明文兼容：Msg 非 base64 密文时尝试直接解析 JSON
	if !looksLikeCipher(env.Msg) {
		return jsonDecodeString(env.Msg, out)
	}
	return crypto.Unseal(a.privateKey.key, &env, out)
}

func (a *API) register(w http.ResponseWriter, r *http.Request) {
	var req registerReq
	if err := a.decodeEnvelope(r, &req); err != nil {
		Fail(w, http.StatusBadRequest, CodeBadParam, err.Error(), requestID(r))
		return
	}
	if err := crypto.CheckTimestamp(req.Timestamp, 30*time.Second); err != nil {
		Fail(w, http.StatusBadRequest, CodeTimestamp, err.Error(), requestID(r))
		return
	}
	exportIP := strings.TrimSpace(req.ExportIP)
	if exportIP == "" {
		exportIP = a.clientIP(r)
	}
	n := registry.Node{
		ExportIP: exportIP, Province: req.Province, City: req.City,
		Protocols: req.Protocols,
	}
	got, dup, err := a.backend.Register(r.Context(), n)
	if err != nil {
		Fail(w, http.StatusInternalServerError, CodeInternal, err.Error(), requestID(r))
		return
	}
	// 下发节点实际归属 frps 的连接信息：可能是别的 server 上的 frps，
	// 不能固定用处理本次请求的 server 本地信息。
	info, err := a.backend.FRPInfoFor(r.Context(), got)
	if err != nil {
		info = a.backend.FRPInfo()
	}
	info["node_id"] = got.ID
	info["remote_port"] = got.RemotePort
	code := CodeOK
	if dup {
		code = CodeRegistered
	}
	WriteJSON(w, http.StatusOK, code, "ok", info, requestID(r))
}

func (a *API) heartbeat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req heartbeatReq
	if err := a.decodeEnvelope(r, &req); err != nil {
		Fail(w, http.StatusBadRequest, CodeBadParam, err.Error(), requestID(r))
		return
	}
	if err := a.backend.Heartbeat(r.Context(), id, req.Stats); err != nil {
		Fail(w, http.StatusNotFound, CodeNodeNotFound, err.Error(), requestID(r))
		return
	}
	OK(w, map[string]any{"status": "active"}, requestID(r))
}

func (a *API) deregister(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.backend.Deregister(r.Context(), id); err != nil {
		Fail(w, http.StatusNotFound, CodeNodeNotFound, err.Error(), requestID(r))
		return
	}
	OK(w, nil, requestID(r))
}

func (a *API) nodeConfig(w http.ResponseWriter, r *http.Request) {
	ip := r.URL.Query().Get("export_ip")
	if ip == "" {
		Fail(w, http.StatusBadRequest, CodeBadParam, "export_ip required", requestID(r))
		return
	}
	OK(w, a.backend.FRPInfo(), requestID(r))
}

func (a *API) listProxies(w http.ResponseWriter, r *http.Request) {
	if !a.authGateway(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	city := parseUint32(r.URL.Query().Get("city"))
	province := parseUint32(r.URL.Query().Get("province"))
	protocol := r.URL.Query().Get("protocol")
	list, err := a.backend.ListProxies(r.Context(), city, province, protocol)
	if err != nil {
		Fail(w, http.StatusInternalServerError, CodeInternal, err.Error(), requestID(r))
		return
	}
	OK(w, map[string]any{"items": list, "total": len(list), "page": 1, "page_size": len(list)}, requestID(r))
}

func (a *API) getProxy(w http.ResponseWriter, r *http.Request) {
	if !a.authGateway(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	p, err := a.backend.ProxyByID(r.Context(), r.PathValue("id"))
	if err != nil {
		Fail(w, http.StatusNotFound, CodeProxyExpired, err.Error(), requestID(r))
		return
	}
	OK(w, p, requestID(r))
}

func (a *API) poolChanges(w http.ResponseWriter, r *http.Request) {
	if !a.authGateway(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	since := parseUint64(r.URL.Query().Get("since"))
	version, _ := a.backend.Version(r.Context())
	changes := make([]any, 0)
	if since < version {
		list, _ := a.backend.ListProxies(r.Context(), 0, 0, "")
		for _, p := range list {
			changes = append(changes, map[string]any{"op": "upsert", "proxy": p})
		}
	}
	OK(w, map[string]any{"version": version, "changes": changes, "has_more": false}, requestID(r))
}

func (a *API) poolSnapshot(w http.ResponseWriter, r *http.Request) {
	if !a.authGateway(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	list, _ := a.backend.ListProxies(r.Context(), 0, 0, "")
	v, _ := a.backend.Version(r.Context())
	OK(w, map[string]any{"version": v, "items": list}, requestID(r))
}

func (a *API) feedback(w http.ResponseWriter, r *http.Request) {
	if !a.authGateway(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	var req feedbackReq
	if err := jsonDecode(r, &req); err != nil {
		Fail(w, http.StatusBadRequest, CodeBadParam, err.Error(), requestID(r))
		return
	}
	if err := a.backend.Feedback(r.Context(), r.PathValue("id"), req.Result, req.Reason); err != nil {
		Fail(w, http.StatusInternalServerError, CodeInternal, err.Error(), requestID(r))
		return
	}
	OK(w, nil, requestID(r))
}

func (a *API) adminNodes(w http.ResponseWriter, r *http.Request) {
	if !a.authAdmin(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	nodes, err := a.backend.ListNodes(r.Context())
	if err != nil {
		Fail(w, http.StatusInternalServerError, CodeInternal, err.Error(), requestID(r))
		return
	}
	OK(w, nodes, requestID(r))
}

func (a *API) adminStats(w http.ResponseWriter, r *http.Request) {
	if !a.authAdmin(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	nodes, err := a.backend.ListNodes(r.Context())
	if err != nil {
		Fail(w, http.StatusInternalServerError, CodeInternal, err.Error(), requestID(r))
		return
	}
	OK(w, map[string]any{"nodes": len(nodes)}, requestID(r))
}

func (a *API) adminProxyMap(w http.ResponseWriter, r *http.Request) {
	if !a.authAdmin(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	list, _ := a.backend.ListProxies(r.Context(), 0, 0, "")
	OK(w, map[string]any{"proxies": list}, requestID(r))
}

func (a *API) adminCleanup(w http.ResponseWriter, r *http.Request) {
	if !a.authAdmin(r) {
		Fail(w, http.StatusUnauthorized, CodeAuthFailed, "unauthorized", requestID(r))
		return
	}
	taskID, err := a.backend.Cleanup(r.Context())
	if err != nil {
		Fail(w, http.StatusInternalServerError, CodeInternal, err.Error(), requestID(r))
		return
	}
	OK(w, map[string]any{"task_id": taskID, "status": "running"}, requestID(r))
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	OK(w, map[string]any{"status": "up"}, requestID(r))
}

func (a *API) ready(w http.ResponseWriter, r *http.Request) {
	if _, err := a.backend.Version(r.Context()); err != nil {
		Fail(w, http.StatusServiceUnavailable, CodeDependency, err.Error(), requestID(r))
		return
	}
	OK(w, map[string]any{"status": "ready"}, requestID(r))
}

func (a *API) systemInfo(w http.ResponseWriter, r *http.Request) {
	OK(w, map[string]any{"module": "neko-server"}, requestID(r))
}

func (a *API) myip(w http.ResponseWriter, r *http.Request) {
	OK(w, map[string]any{"ip": a.clientIP(r)}, requestID(r))
}

// 辅助类型
type registerReq struct {
	ExportIP  string   `json:"export_ip"`
	Province  uint32   `json:"province"`
	City      uint32   `json:"city"`
	Protocols []string `json:"protocols"`
	Timestamp int64    `json:"timestamp"`
}

type heartbeatReq struct {
	ExportIP string             `json:"export_ip"`
	Stats    registry.NodeStats `json:"stats"`
}

type feedbackReq struct {
	Result string `json:"result"`
	Reason string `json:"reason"`
}

func parseUint32(s string) uint32 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 32)
	return uint32(v)
}

func parseUint64(s string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return v
}
