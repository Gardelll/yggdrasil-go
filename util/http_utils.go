/*
 * Copyright (C) 2022-2025. Gardel <gardel741@outlook.com> and contributors
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package util

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

// blockedCIDRs lists IP ranges that must never be reached by outbound requests
// initiated from user-supplied URLs (SSRF protection).
var blockedCIDRs = func() []*net.IPNet {
	cidrs := []string{
		"127.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"169.254.0.0/16",
		"0.0.0.0/8",
		"240.0.0.0/4",
		"::1/128",
		"fc00::/7",
		"fe80::/10",
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

// blockedHostnames is a lower-cased blacklist of literal host names that should
// never be resolved for outbound, user-controlled requests.
var blockedHostnames = map[string]struct{}{
	"localhost":     {},
	"ip6-localhost": {},
	"ip6-loopback":  {},
}

// defaultIsHostBlocked is the production policy for entry-level URL validation.
// 通过 hook 间接调用而非裸 var，避免测试在并发场景里覆盖全局函数变量造成
// `go test -race` 报告 data race（DialContext / CheckRedirect 与测试 goroutine
// 同时读写同一 var）。
func defaultIsHostBlocked(host string) bool {
	if host == "" {
		return true
	}
	host = strings.TrimSpace(host)
	// Strip IPv6 brackets.
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	lower := strings.ToLower(host)
	if _, ok := blockedHostnames[lower]; ok {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ipBlocked(ip)
	}
	// Resolve hostname; reject if any returned address is blocked.
	addrs, err := net.LookupIP(host)
	if err != nil || len(addrs) == 0 {
		// If resolution fails we let the request proceed and surface the
		// transport-level error to the caller. We deliberately do NOT treat
		// resolution failure as blocked: legitimate DNS hiccups should not be
		// reported as SSRF.
		return false
	}
	for _, ip := range addrs {
		if ipBlocked(ip) {
			return true
		}
	}
	return false
}

func ipBlocked(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range blockedCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// hostBlockerHook / addrBlockerHook 持有 SSRF 校验函数，通过 atomic.Pointer
// 包装，使测试可在不引入数据竞争的前提下替换策略。生产代码永远不应改写它们。
var (
	hostBlockerHook atomic.Pointer[func(string) bool]
	addrBlockerHook atomic.Pointer[func(net.IP) bool]
)

func init() {
	hb := func(host string) bool { return defaultIsHostBlocked(host) }
	ab := func(ip net.IP) bool { return ipBlocked(ip) }
	hostBlockerHook.Store(&hb)
	addrBlockerHook.Store(&ab)
}

// IsHostBlocked reports whether host (a hostname or IP literal, optionally
// wrapped in brackets) should be rejected for outbound, user-controlled
// HTTP requests because it points at loopback, link-local, or private space.
func IsHostBlocked(host string) bool {
	return (*hostBlockerHook.Load())(host)
}

// IsAddrBlocked reports whether an IP address resolved at dial time or
// redirect time should be refused. Separate hook from IsHostBlocked so
// tests targeting the entry-level check do not silently disable the
// deeper checks.
func IsAddrBlocked(ip net.IP) bool {
	return (*addrBlockerHook.Load())(ip)
}

// SetHostBlockerForTest atomically replaces the entry-level host blocker and
// returns a function that restores the previous value. Test-only helper —
// production callers must not invoke this. The atomic.Pointer indirection
// keeps `go test -race` clean even when the dial goroutine concurrently
// reads through IsHostBlocked.
func SetHostBlockerForTest(fn func(string) bool) (restore func()) {
	prev := hostBlockerHook.Load()
	hostBlockerHook.Store(&fn)
	return func() { hostBlockerHook.Store(prev) }
}

// SetAddrBlockerForTest is the test counterpart for IsAddrBlocked. Same
// constraints as SetHostBlockerForTest.
func SetAddrBlockerForTest(fn func(net.IP) bool) (restore func()) {
	prev := addrBlockerHook.Load()
	addrBlockerHook.Store(&fn)
	return func() { addrBlockerHook.Store(prev) }
}

// SafeOutboundHTTPClient returns an *http.Client suitable for fetching
// user-supplied URLs. In addition to a request timeout it installs two SSRF
// guards that close gaps left by an entry-level ValidateOutboundURL check:
//
//  1. A custom DialContext that resolves the target host immediately before
//     connecting and rejects every returned address that fails IsAddrBlocked.
//     This defeats DNS rebinding: a hostname that resolved to a public IP
//     at validation time but later returns 127.0.0.1 / 169.254.169.254 /
//     RFC1918 cannot be reached.
//  2. A CheckRedirect callback that re-validates every hop. A whitelisted
//     external host can no longer 30x-redirect to http://127.0.0.1/ or
//     http://169.254.169.254/latest/meta-data/.
//
// Both guards consult IsAddrBlocked (not the entry-level IsHostBlocked) so
// tests that whitelist httptest's 127.0.0.1 binding via IsHostBlocked do
// not accidentally disable the deeper SSRF protection.
func SafeOutboundHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	var transport *http.Transport
	if ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.Proxy = nil

	baseDialer := &net.Dialer{Timeout: 5 * time.Second}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		// If the host is already an IP literal, check it once and dial.
		if ip := net.ParseIP(host); ip != nil {
			if IsAddrBlocked(ip) {
				return nil, fmt.Errorf("blocked outbound dial to %s", ip)
			}
			return baseDialer.DialContext(ctx, network, addr)
		}
		// Re-resolve at dial time to defeat DNS rebinding. Reject if any
		// returned address is blocked.
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no addresses for %s", host)
		}
		for _, ip := range ips {
			if IsAddrBlocked(ip) {
				return nil, fmt.Errorf("blocked outbound dial: %s resolves to %s", host, ip)
			}
		}
		// 在已通过 SSRF 校验的 IP 集合内逐个尝试，恢复 net.Dialer 默认的
		// happy-eyeballs/双栈回退行为：只用 ips[0] 时一旦它是 IPv6 而本机
		// 出口不通就会立刻报错，旧的 http.Get 在同样的 URL 上能成功。
		// 为防 TOCTOU 这里仍直连已验证的 IP，不重新解析。
		var lastErr error
		for _, ip := range ips {
			conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
			// 上下文取消（用户超时）立即退出，不必继续尝试。
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, lastErr
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("redirect to non-http(s) scheme %q refused", req.URL.Scheme)
			}
			host := req.URL.Hostname()
			if host == "" {
				return errors.New("redirect missing host")
			}
			if ip := net.ParseIP(host); ip != nil {
				if IsAddrBlocked(ip) {
					return fmt.Errorf("redirect to blocked address %s refused", ip)
				}
				return nil
			}
			ips, err := net.DefaultResolver.LookupIP(req.Context(), "ip", host)
			if err != nil {
				return fmt.Errorf("redirect host lookup failed: %w", err)
			}
			for _, ip := range ips {
				if IsAddrBlocked(ip) {
					return fmt.Errorf("redirect to %s blocked (resolves to %s)", host, ip)
				}
			}
			return nil
		},
	}
}

// ValidateOutboundURL parses raw and returns the parsed URL after rejecting
// non-http(s) schemes and hosts resolving to loopback/private/link-local
// address space. Returns a YggdrasilError suitable for direct propagation.
func ValidateOutboundURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		e := NewIllegalArgumentError("Invalid URL: " + err.Error())
		return nil, &e
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		e := NewIllegalArgumentError("Only http(s) URLs are allowed")
		return nil, &e
	}
	host := u.Hostname()
	if host == "" {
		e := NewIllegalArgumentError("URL missing host")
		return nil, &e
	}
	if IsHostBlocked(host) {
		e := NewIllegalArgumentError("Refusing to fetch from blocked host")
		return nil, &e
	}
	return u, nil
}

// HTTPResponse represents a generic HTTP response with raw body
type HTTPResponse struct {
	StatusCode int
	Body       []byte
	Duration   time.Duration
	IsSuccess  bool
	Error      error
}

// DoHTTPRequestWithContext performs an HTTP request with context and timeout support
func DoHTTPRequestWithContext(ctx context.Context, client *http.Client, method, url string, body []byte, timeout time.Duration) (*HTTPResponse, error) {
	// Create request context with timeout
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Create HTTP request
	var req *http.Request
	var err error
	if body != nil && len(body) > 0 {
		req, err = http.NewRequestWithContext(reqCtx, method, url, bytes.NewReader(body))
	} else {
		req, err = http.NewRequestWithContext(reqCtx, method, url, nil)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if method == "POST" || method == "PUT" || method == "PATCH" {
		// Set headers
		req.Header.Set("Content-Type", "application/json")
	}

	// Execute request
	start := time.Now()
	resp, err := client.Do(req)
	duration := time.Since(start)

	if err != nil {
		return &HTTPResponse{
			Duration:  duration,
			IsSuccess: false,
			Error:     fmt.Errorf("request failed: %w", err),
		}, err
	}
	defer resp.Body.Close()

	// Read response body with an upper bound to guard against OOM from
	// misbehaving upstreams or proxies.
	const maxUpstreamResponseBytes = 10 << 20 // 10 MiB
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponseBytes+1))
	if err != nil {
		return &HTTPResponse{
			StatusCode: resp.StatusCode,
			Duration:   duration,
			IsSuccess:  false,
			Error:      fmt.Errorf("failed to read response body: %w", err),
		}, err
	}
	if len(respBody) > maxUpstreamResponseBytes {
		sizeErr := fmt.Errorf("upstream response body exceeds %d bytes limit", maxUpstreamResponseBytes)
		return &HTTPResponse{
			StatusCode: resp.StatusCode,
			Duration:   duration,
			IsSuccess:  false,
			Error:      sizeErr,
		}, sizeErr
	}

	// Build response
	httpResp := &HTTPResponse{
		StatusCode: resp.StatusCode,
		Body:       respBody,
		Duration:   duration,
		IsSuccess:  resp.StatusCode >= 200 && resp.StatusCode < 300,
	}

	if !httpResp.IsSuccess {
		httpResp.Error = fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	return httpResp, nil
}

// BuildUpstreamHTTPClient constructs an *http.Client whose Transport routes traffic
// through the given proxy URL. proxyURL == "" yields a direct (no-proxy) client.
//
// Supported schemes: http, https (via http.ProxyURL), socks5 (via golang.org/x/net/proxy).
// Userinfo in the URL is forwarded as proxy authentication.
func BuildUpstreamHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not *http.Transport")
	}
	transport := base.Clone()
	// Always clear inherited proxy resolution so behaviour is fully driven by proxyURL.
	transport.Proxy = nil

	if proxyURL == "" {
		return &http.Client{Transport: transport, Timeout: timeout}, nil
	}

	u, err := parseProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}

	switch u.Scheme {
	case "http", "https":
		transport.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		socksURL := *u
		socksURL.Scheme = "socks5"
		dialer, err := proxy.FromURL(&socksURL, proxy.Direct)
		if err != nil {
			return nil, fmt.Errorf("build socks5 dialer: %w", err)
		}
		ctxDialer, ok := dialer.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("socks5 dialer does not implement proxy.ContextDialer; cannot honor request context")
		}
		transport.DialContext = ctxDialer.DialContext
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (supported: http, https, socks5, socks5h)", u.Scheme)
	}

	return &http.Client{Transport: transport, Timeout: timeout}, nil
}
