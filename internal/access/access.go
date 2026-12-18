// Package access 实现出口认证、IP 名单与绕过名单。
package access

import (
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
)

// Rule 描述 IP 规则判定策略。
type Rule struct {
	// Whitelist 是免密名单，支持 IP 或 CIDR；命中者跳过第一段认证，不再作为准入门槛。
	// Blacklist 是准入红线，支持 IP 或 CIDR；命中者无论是否在白名单都拒绝。
	// Bypass 支持域名与后缀（.example.com），用于目标直连绕过。
	Whitelist []string
	Blacklist []string
	Bypass    []string
}

// Controller 管理名单与认证，支持运行时热更新。
type Controller struct {
	// 准入判定只看黑名单（CheckIP）；白名单只决定第一段认证是否可跳过（AuthRequired）。
	// 职责分离：名单外 IP 仍可凭账号密码接入，不会被白名单拒之门外。
	mu        sync.RWMutex
	user      string
	password  string
	whitelist *netList
	blacklist *netList
	bypass    *domainList
}

// New 创建 Controller。user/password 为空时不做认证。
func New(user, password string, rule Rule) (*Controller, error) {
	// New 创建 Controller。
	// user/password 均为空时跳过认证；名单格式非法返回错误。
	wl, err := newNetList(rule.Whitelist)
	if err != nil {
		return nil, fmt.Errorf("whitelist: %w", err)
	}
	bl, err := newNetList(rule.Blacklist)
	if err != nil {
		return nil, fmt.Errorf("blacklist: %w", err)
	}
	bp, err := newDomainList(rule.Bypass)
	if err != nil {
		return nil, fmt.Errorf("bypass: %w", err)
	}
	return &Controller{
		user: user, password: password,
		whitelist: wl, blacklist: bl, bypass: bp,
	}, nil
}

// CheckIP 返回 nil 表示允许接入，否则返回拒绝原因。
//
// 只做准入红线判定：黑名单命中或非法 IP 拒绝。白名单不参与准入——名单外 IP
// 同样允许接入，只是仍需账号密码认证（由 AuthRequired 判定）。这样白名单纯粹是
// 免密名单，不会把持凭证的合法客户端挡在门外（RULES N15）。
func (c *Controller) CheckIP(ipStr string) error {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return fmt.Errorf("invalid ip: %q", ipStr)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.blacklist != nil && c.blacklist.contains(ip) {
		return fmt.Errorf("ip %s is blacklisted", ip)
	}
	return nil
}

// AuthRequired 判断指定客户端 IP 是否仍需账号密码认证。
//
// 语义：命中白名单的 IP 是受信任的内网入口，可跳过代理认证；
// 白名单为空时按"所有人都要认证"处理（保持原有行为，避免误放行）；
// 黑名单由 CheckIP 独立拒绝，本方法不重复判定；非法 IP 保守地要求认证。
// 该方法供 proxy 在 SOCKS5 方法协商与 HTTP Basic 校验前调用。
func (c *Controller) AuthRequired(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return true
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.whitelist == nil || c.whitelist.size() == 0 {
		return true
	}
	return !c.whitelist.contains(ip)
}

// ShouldBypass 判断目标主机是否在绕过名单。
func (c *Controller) ShouldBypass(host string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.bypass != nil && c.bypass.match(host)
}

// CheckCredentials 校验 HTTP Basic 用户名密码。
func (c *Controller) CheckCredentials(user, pass string) bool {
	// CheckCredentials 用恒定时间比较校验用户名密码，避免时序侧信道。
	if c.user == "" && c.password == "" {
		return true
	}
	uOK := subtle.ConstantTimeCompare([]byte(user), []byte(c.user)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(pass), []byte(c.password)) == 1
	return uOK && pOK
}

// CheckBasicAuth 从 HTTP 请求中校验 Basic 认证。
func (c *Controller) CheckBasicAuth(r *http.Request) bool {
	// CheckBasicAuth 从 HTTP 请求中读取 Basic 认证并校验。
	u, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return c.CheckCredentials(u, p)
}

// Rules 返回当前名单的快照，供面板查询展示。
//
// 返回的是副本切片，调用方修改不会影响 Controller 内部状态；并发安全。
func (c *Controller) Rules() Rule {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Rule{
		Whitelist: append([]string(nil), c.whitelist.entries()...),
		Blacklist: append([]string(nil), c.blacklist.entries()...),
		Bypass:    append([]string(nil), c.bypass.entries()...),
	}
}

// UpdateRule 热更新名单。
func (c *Controller) UpdateRule(rule Rule) error {
	// UpdateRule 热更新名单，参数同 New 的 rule。
	wl, err := newNetList(rule.Whitelist)
	if err != nil {
		return fmt.Errorf("whitelist: %w", err)
	}
	bl, err := newNetList(rule.Blacklist)
	if err != nil {
		return fmt.Errorf("blacklist: %w", err)
	}
	bp, err := newDomainList(rule.Bypass)
	if err != nil {
		return fmt.Errorf("bypass: %w", err)
	}
	c.mu.Lock()
	c.whitelist, c.blacklist, c.bypass = wl, bl, bp
	c.mu.Unlock()
	return nil
}

// netList 存储 CIDR / 单 IP。
type netList struct {
	nets []*net.IPNet
	ips  []net.IP
}

func newNetList(entries []string) (*netList, error) {
	l := &netList{}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if strings.Contains(e, "/") {
			_, n, err := net.ParseCIDR(e)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", e, err)
			}
			l.nets = append(l.nets, n)
			continue
		}
		ip := net.ParseIP(e)
		if ip == nil {
			return nil, fmt.Errorf("invalid IP %q", e)
		}
		l.ips = append(l.ips, ip)
	}
	return l, nil
}

// entries 返回名单的原始字符串形式（单 IP 与 CIDR），供面板展示。
func (l *netList) entries() []string {
	if l == nil {
		return nil
	}
	out := make([]string, 0, len(l.nets)+len(l.ips))
	for _, ip := range l.ips {
		out = append(out, ip.String())
	}
	for _, n := range l.nets {
		out = append(out, n.String())
	}
	return out
}

func (l *netList) size() int {
	if l == nil {
		return 0
	}
	return len(l.nets) + len(l.ips)
}

func (l *netList) contains(ip net.IP) bool {
	if l == nil {
		return false
	}
	for _, n := range l.nets {
		if n.Contains(ip) {
			return true
		}
	}
	for _, x := range l.ips {
		if x.Equal(ip) {
			return true
		}
	}
	return false
}

// domainList 存储绕过域名，支持精确与后缀匹配。
type domainList struct {
	exact  map[string]struct{}
	suffix []string
	raw    []string // 原始条目，供面板展示（exact/suffix 已规范化，无法还原）
}

func newDomainList(entries []string) (*domainList, error) {
	d := &domainList{exact: make(map[string]struct{})}
	for _, e := range entries {
		trimmed := strings.TrimSpace(e)
		if trimmed == "" {
			continue
		}
		d.raw = append(d.raw, trimmed)
		e = strings.ToLower(trimmed)
		if strings.HasPrefix(e, ".") || strings.HasPrefix(e, "*.") {
			d.suffix = append(d.suffix, strings.TrimPrefix(strings.TrimPrefix(e, "*"), "."))
			continue
		}
		d.exact[e] = struct{}{}
	}
	return d, nil
}

// entries 返回绕过名单的原始条目副本，供面板展示。
func (d *domainList) entries() []string {
	if d == nil {
		return nil
	}
	return append([]string(nil), d.raw...)
}

func (d *domainList) match(host string) bool {
	if d == nil {
		return false
	}
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if _, ok := d.exact[host]; ok {
		return true
	}
	for _, s := range d.suffix {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}
