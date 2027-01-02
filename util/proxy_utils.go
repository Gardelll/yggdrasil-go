/*
 * Copyright (C) 2025. Gardel <gardel741@outlook.com> and contributors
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
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// DialContextFunc matches net.Dialer.DialContext (and go-mail's DialContextFunc,
// which has an identical underlying type so the two convert freely).
type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

// ProxySourceConfig is the source label returned by ResolveProxyWithEnv when the
// value came from the INI file rather than the environment.
const ProxySourceConfig = "config"

// proxyDialTimeout bounds the TCP connect to the proxy itself. The caller's
// context still governs the whole dial; this is only a backstop for callers
// that pass a context without a deadline.
const proxyDialTimeout = 30 * time.Second

// UpstreamProxyEnvVars lists the environment variables consulted for the
// default upstream proxy, in precedence order. Upstream endpoints are HTTPS, so
// HTTPS_PROXY wins over the protocol-agnostic ALL_PROXY, which in turn wins over
// the http-only HTTP_PROXY. Uppercase before lowercase, matching the convention
// of net/http's ProxyFromEnvironment.
var UpstreamProxyEnvVars = []string{
	"HTTPS_PROXY", "https_proxy",
	"ALL_PROXY", "all_proxy",
	"HTTP_PROXY", "http_proxy",
}

// SMTPProxyEnvVars lists the environment variables consulted for the SMTP proxy.
//
// HTTP_PROXY / HTTPS_PROXY are deliberately *not* in this list: they are defined
// for HTTP traffic, and corporate HTTP proxies routinely refuse CONNECT to the
// mail ports (25/465/587). Inheriting them would silently break mail delivery on
// hosts that merely have a web proxy configured. Use the protocol-agnostic
// ALL_PROXY, or the dedicated SMTP_PROXY, to route mail through a proxy.
var SMTPProxyEnvVars = []string{
	"SMTP_PROXY", "smtp_proxy",
	"ALL_PROXY", "all_proxy",
}

// ProxyFromEnv returns the first non-empty value among the given environment
// variables together with the name of the variable it came from. Both are ""
// when none of them is set.
func ProxyFromEnv(names []string) (value string, source string) {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v, name
		}
	}
	return "", ""
}

// ResolveProxyWithEnv merges an explicitly configured proxy value with the
// environment fallback. The configuration file always wins:
//
//	configured == "<url>"            -> validated and used         (source: "config")
//	configured == ProxyDirectKeyword -> direct, environment ignored (source: "config")
//	configured == ""                 -> first non-empty env var     (source: var name)
//
// The returned proxy URL is "" when the result is a direct connection. source is
// returned even alongside an error so callers can attribute the failure to the
// right place (INI section vs. environment variable).
//
// Environment values may omit the scheme ("proxy.example.com:8080"), in which
// case http:// is assumed — same leniency as net/http's ProxyFromEnvironment.
// Values from the config file must carry an explicit scheme.
func ResolveProxyWithEnv(configured string, envNames []string) (proxyURL string, source string, err error) {
	if configured = strings.TrimSpace(configured); configured != "" {
		if strings.EqualFold(configured, ProxyDirectKeyword) {
			return "", ProxySourceConfig, nil
		}
		if err := ValidateProxyURL(configured); err != nil {
			return "", ProxySourceConfig, err
		}
		return configured, ProxySourceConfig, nil
	}

	value, source := ProxyFromEnv(envNames)
	if value == "" {
		return "", "", nil
	}
	if strings.EqualFold(value, ProxyDirectKeyword) {
		return "", source, nil
	}
	value = normalizeEnvProxyURL(value)
	if err := ValidateProxyURL(value); err != nil {
		return "", source, err
	}
	return value, source, nil
}

// normalizeEnvProxyURL prepends http:// to a scheme-less environment value so
// that the widespread `http_proxy=proxy.example.com:8080` form works.
func normalizeEnvProxyURL(value string) string {
	if strings.Contains(value, "://") {
		return value
	}
	return "http://" + value
}

func parseProxyURL(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil {
		// url.Error formats the original URL, which may contain credentials.
		return nil, errors.New("invalid proxy URL syntax")
	}
	return u, nil
}

// RedactProxyForLog returns a proxy URL with userinfo stripped, suitable for logs.
// Returns "direct" for the empty input.
func RedactProxyForLog(proxyURL string) string {
	if proxyURL == "" {
		return "direct"
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return "<invalid>"
	}
	u.User = nil
	return u.String()
}

// BuildProxyDialContext returns a DialContextFunc that tunnels raw TCP through
// proxyURL. proxyURL == "" yields a plain direct dialer.
//
// Supported schemes: socks5 (golang.org/x/net/proxy) and http/https (CONNECT
// tunnel, implemented here). net/http's own proxy support is not reusable for
// protocols other than HTTP, which is why SMTP needs this.
//
// When tlsConfig is non-nil the tunnelled connection is wrapped in TLS right
// after the proxy handshake — required for implicit TLS (SMTPS on 465), because
// go-mail skips its own tls.Dialer as soon as a custom DialContextFunc is set
// and would otherwise speak plaintext into a TLS-only port. An empty
// tlsConfig.ServerName is filled in from the dial address.
func BuildProxyDialContext(proxyURL string, tlsConfig *tls.Config) (DialContextFunc, error) {
	dial := DialContextFunc((&net.Dialer{Timeout: proxyDialTimeout}).DialContext)

	if proxyURL = strings.TrimSpace(proxyURL); proxyURL != "" {
		u, err := parseProxyURL(proxyURL)
		if err != nil {
			return nil, err
		}
		switch u.Scheme {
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
			dial = ctxDialer.DialContext
		case "http", "https":
			connect := &connectDialer{proxyURL: u, dialer: &net.Dialer{Timeout: proxyDialTimeout}}
			dial = connect.DialContext
		default:
			return nil, fmt.Errorf("unsupported proxy scheme %q (supported: http, https, socks5, socks5h)", u.Scheme)
		}
	}

	if tlsConfig == nil {
		return dial, nil
	}
	inner := dial
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := inner(ctx, network, address)
		if err != nil {
			return nil, err
		}
		cfg := tlsConfig.Clone()
		if cfg.ServerName == "" {
			host, _, splitErr := net.SplitHostPort(address)
			if splitErr != nil {
				host = address
			}
			cfg.ServerName = host
		}
		tlsConn := tls.Client(conn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("tls handshake with %s: %w", address, err)
		}
		return tlsConn, nil
	}, nil
}

// connectDialer tunnels TCP through an HTTP(S) proxy using the CONNECT method.
type connectDialer struct {
	proxyURL *url.URL
	dialer   *net.Dialer
}

func (d *connectDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("http proxy cannot tunnel network %q", network)
	}

	conn, err := d.dialer.DialContext(ctx, "tcp", proxyDialAddress(d.proxyURL))
	if err != nil {
		return nil, fmt.Errorf("dial proxy %s: %w", d.proxyURL.Host, err)
	}

	// net.Conn 不认识 context，握手期间被取消只能靠关闭连接来打断阻塞的
	// Read/Write。handshakeDone 加锁判定，避免「ctx 恰好在握手成功那一刻取消」
	// 时看门狗把已经交还给调用方的连接关掉。
	var (
		handshakeMu   sync.Mutex
		handshakeDone bool
	)
	stopWatchdog := context.AfterFunc(ctx, func() {
		handshakeMu.Lock()
		defer handshakeMu.Unlock()
		if !handshakeDone {
			_ = conn.Close()
		}
	})
	defer stopWatchdog()

	// 没有 deadline 的 ctx 也要兜底：CONNECT 握手阻塞在一个只接连接不说话的
	// 代理上时，看门狗永远不会触发，裸 Read 会一直挂着。
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(proxyDialTimeout)
	}
	_ = conn.SetDeadline(deadline)

	tunnel := net.Conn(conn)
	if d.proxyURL.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: d.proxyURL.Hostname(),
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("tls handshake with proxy %s: %w", d.proxyURL.Host, err)
		}
		tunnel = tlsConn
	}

	// URL.Opaque 让 Request.Write 发出 "CONNECT host:port HTTP/1.1"，
	// 这正是代理期望的 request-target 形式。
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: address},
		Host:   address,
		Header: make(http.Header),
	}
	if user := d.proxyURL.User; user != nil {
		password, _ := user.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
		req.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}
	if err := req.Write(tunnel); err != nil {
		_ = tunnel.Close()
		return nil, fmt.Errorf("send CONNECT to proxy %s: %w", d.proxyURL.Host, err)
	}

	reader := bufio.NewReader(tunnel)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		_ = tunnel.Close()
		return nil, fmt.Errorf("read CONNECT response from proxy %s: %w", d.proxyURL.Host, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = tunnel.Close()
		return nil, fmt.Errorf("proxy %s refused CONNECT to %s: %s", d.proxyURL.Host, address, resp.Status)
	}
	// 清掉握手期 deadline，之后的读写超时由调用方（SMTP 会话）自己管理。
	_ = tunnel.SetDeadline(time.Time{})

	handshakeMu.Lock()
	if err := ctx.Err(); err != nil {
		handshakeDone = true
		handshakeMu.Unlock()
		_ = tunnel.Close()
		return nil, err
	}
	handshakeDone = true
	handshakeMu.Unlock()

	if reader.Buffered() > 0 {
		// 200 之后紧跟着的字节已经被 bufio 读进缓冲区了。SMTP 是服务端先说话
		// 的协议，源站的 "220 ..." 问候语和代理的 200 常常在同一个 read 里到达，
		// 所以这既不是异常也不能丢：把缓冲交给调用方继续读。
		// （net/http 在同样的位置可以直接丢弃 reader，因为它只用 CONNECT 隧道
		// 跑 TLS，而 TLS 是客户端先说话。）
		return &bufferedConn{Conn: tunnel, reader: reader}, nil
	}
	return tunnel, nil
}

// bufferedConn hands out bytes that were read ahead into reader before falling
// through to the underlying connection.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// proxyDialAddress returns the host:port to dial for a proxy URL, filling in the
// scheme's default port when the URL omits it.
func proxyDialAddress(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	if u.Scheme == "https" {
		return net.JoinHostPort(u.Hostname(), "443")
	}
	return net.JoinHostPort(u.Hostname(), "80")
}
