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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// allProxyEnvVars is every variable this package may read, used by tests to
// start from a known-clean environment regardless of the developer's shell.
var allProxyEnvVars = []string{
	"HTTPS_PROXY", "https_proxy",
	"HTTP_PROXY", "http_proxy",
	"ALL_PROXY", "all_proxy",
	"SMTP_PROXY", "smtp_proxy",
}

// clearProxyEnv blanks every proxy variable for the duration of the test.
// t.Setenv restores the previous values on cleanup, and ProxyFromEnv treats an
// empty value as unset.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range allProxyEnvVars {
		t.Setenv(name, "")
	}
}

// connectRequest records what a fake CONNECT proxy saw for one tunnel.
type connectRequest struct {
	target string
	auth   string
}

// startFakeConnectProxy starts a minimal HTTP proxy that only understands
// CONNECT. It records every tunnel request, replies with the given status line
// and, when that status is 200, pipes both directions to the requested target.
func startFakeConnectProxy(t *testing.T, statusLine string, recorded *[]connectRequest, mu *sync.Mutex) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				reader := bufio.NewReader(client)
				requestLine, err := reader.ReadString('\n')
				if err != nil {
					_ = client.Close()
					return
				}
				fields := strings.Fields(strings.TrimSpace(requestLine))
				request := connectRequest{}
				if len(fields) >= 2 {
					request.target = fields[1]
				}
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						_ = client.Close()
						return
					}
					line = strings.TrimRight(line, "\r\n")
					if line == "" {
						break
					}
					if name, value, ok := strings.Cut(line, ":"); ok &&
						strings.EqualFold(strings.TrimSpace(name), "Proxy-Authorization") {
						request.auth = strings.TrimSpace(value)
					}
				}
				if mu != nil {
					mu.Lock()
					*recorded = append(*recorded, request)
					mu.Unlock()
				}

				if !strings.HasPrefix(statusLine, "200") || len(fields) < 2 || fields[0] != http.MethodConnect {
					_, _ = client.Write([]byte("HTTP/1.1 " + statusLine + "\r\n\r\n"))
					_ = client.Close()
					return
				}
				target, err := net.Dial("tcp", request.target)
				if err != nil {
					_, _ = client.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					_ = client.Close()
					return
				}
				_, _ = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
				go func() {
					defer func() { _ = target.Close() }()
					_, _ = io.Copy(target, reader)
				}()
				go func() {
					defer func() { _ = client.Close() }()
					_, _ = io.Copy(client, target)
				}()
			}(conn)
		}
	}()

	return ln.Addr().String()
}

// startEchoServer starts a TCP server that echoes everything back.
func startEchoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestProxyFromEnv(t *testing.T) {
	t.Run("nothing set", func(t *testing.T) {
		clearProxyEnv(t)
		value, source := ProxyFromEnv(UpstreamProxyEnvVars)
		if value != "" || source != "" {
			t.Errorf("ProxyFromEnv() = (%q, %q), want empty", value, source)
		}
	})

	t.Run("HTTPS_PROXY wins over HTTP_PROXY and ALL_PROXY", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("HTTP_PROXY", "http://http-only:8080")
		t.Setenv("ALL_PROXY", "socks5://all:1080")
		t.Setenv("HTTPS_PROXY", "http://https-first:8080")
		value, source := ProxyFromEnv(UpstreamProxyEnvVars)
		if value != "http://https-first:8080" || source != "HTTPS_PROXY" {
			t.Errorf("ProxyFromEnv() = (%q, %q), want (http://https-first:8080, HTTPS_PROXY)", value, source)
		}
	})

	t.Run("uppercase wins over lowercase", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("https_proxy", "http://lower:8080")
		t.Setenv("HTTPS_PROXY", "http://upper:8080")
		value, source := ProxyFromEnv(UpstreamProxyEnvVars)
		if value != "http://upper:8080" || source != "HTTPS_PROXY" {
			t.Errorf("ProxyFromEnv() = (%q, %q), want (http://upper:8080, HTTPS_PROXY)", value, source)
		}
	})

	t.Run("ALL_PROXY fallback", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("all_proxy", "socks5://127.0.0.1:1080")
		value, source := ProxyFromEnv(UpstreamProxyEnvVars)
		if value != "socks5://127.0.0.1:1080" || source != "all_proxy" {
			t.Errorf("ProxyFromEnv() = (%q, %q), want (socks5://127.0.0.1:1080, all_proxy)", value, source)
		}
	})

	t.Run("SMTP ignores HTTP_PROXY", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("HTTP_PROXY", "http://web-proxy:8080")
		t.Setenv("HTTPS_PROXY", "http://web-proxy:8443")
		if value, source := ProxyFromEnv(SMTPProxyEnvVars); value != "" {
			t.Errorf("SMTP must not inherit web proxies, got (%q, %q)", value, source)
		}
		t.Setenv("SMTP_PROXY", "socks5://mail-proxy:1080")
		value, source := ProxyFromEnv(SMTPProxyEnvVars)
		if value != "socks5://mail-proxy:1080" || source != "SMTP_PROXY" {
			t.Errorf("ProxyFromEnv() = (%q, %q), want (socks5://mail-proxy:1080, SMTP_PROXY)", value, source)
		}
	})
}

func TestResolveProxyWithEnv(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		env        map[string]string
		wantProxy  string
		wantSource string
		wantError  bool
	}{
		{
			name:       "config wins over env",
			configured: "socks5://127.0.0.1:1080",
			env:        map[string]string{"HTTPS_PROXY": "http://env:8080"},
			wantProxy:  "socks5://127.0.0.1:1080",
			wantSource: ProxySourceConfig,
		},
		{
			name:       "config direct ignores env",
			configured: "direct",
			env:        map[string]string{"HTTPS_PROXY": "http://env:8080"},
			wantProxy:  "",
			wantSource: ProxySourceConfig,
		},
		{
			name:       "empty config falls back to env",
			configured: "",
			env:        map[string]string{"HTTPS_PROXY": "http://env:8080"},
			wantProxy:  "http://env:8080",
			wantSource: "HTTPS_PROXY",
		},
		{
			name:       "whitespace-only config falls back to env",
			configured: "   ",
			env:        map[string]string{"ALL_PROXY": "socks5://env:1080"},
			wantProxy:  "socks5://env:1080",
			wantSource: "ALL_PROXY",
		},
		{
			name:       "scheme-less env value defaults to http",
			configured: "",
			env:        map[string]string{"HTTP_PROXY": "proxy.example.com:8080"},
			wantProxy:  "http://proxy.example.com:8080",
			wantSource: "HTTP_PROXY",
		},
		{
			name:       "env direct keyword means direct",
			configured: "",
			env:        map[string]string{"HTTPS_PROXY": "direct"},
			wantProxy:  "",
			wantSource: "HTTPS_PROXY",
		},
		{
			name:       "nothing configured anywhere",
			configured: "",
			env:        nil,
			wantProxy:  "",
			wantSource: "",
		},
		{
			name:       "invalid config value is attributed to config",
			configured: "ftp://nope:21",
			env:        nil,
			wantSource: ProxySourceConfig,
			wantError:  true,
		},
		{
			name:       "invalid env value is attributed to the variable",
			configured: "",
			env:        map[string]string{"ALL_PROXY": "socks4://nope:1080"},
			wantSource: "ALL_PROXY",
			wantError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearProxyEnv(t)
			for name, value := range tt.env {
				t.Setenv(name, value)
			}
			gotProxy, gotSource, err := ResolveProxyWithEnv(tt.configured, UpstreamProxyEnvVars)
			if (err != nil) != tt.wantError {
				t.Fatalf("ResolveProxyWithEnv(%q) error = %v, wantError %v", tt.configured, err, tt.wantError)
			}
			if gotProxy != tt.wantProxy {
				t.Errorf("proxy = %q, want %q", gotProxy, tt.wantProxy)
			}
			if gotSource != tt.wantSource {
				t.Errorf("source = %q, want %q", gotSource, tt.wantSource)
			}
		})
	}
}

func TestMalformedProxyErrorsOmitCredentials(t *testing.T) {
	const proxy = "http://test-proxy-user:test-proxy-password@localhost:invalid"
	clearProxyEnv(t)
	t.Setenv("SMTP_PROXY", proxy)
	_, configSource, configErr := ResolveProxyWithEnv(proxy, SMTPProxyEnvVars)
	_, envSource, envErr := ResolveProxyWithEnv("", SMTPProxyEnvVars)
	_, smtpDialErr := BuildProxyDialContext(proxy, nil)
	_, upstreamDialErr := BuildUpstreamHTTPClient(proxy, time.Second)
	if configSource != ProxySourceConfig || envSource != "SMTP_PROXY" {
		t.Fatalf("error sources = %q and %q, want config and SMTP_PROXY", configSource, envSource)
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"configured proxy", configErr},
		{"environment proxy", envErr},
		{"SMTP dialer", smtpDialErr},
		{"upstream HTTP client", upstreamDialErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("malformed proxy URL was accepted")
			}
			if strings.Contains(tc.err.Error(), "test-proxy-user") || strings.Contains(tc.err.Error(), "test-proxy-password") {
				t.Errorf("proxy error includes credentials: %v", tc.err)
			}
		})
	}
}

func TestBuildProxyDialContext_Direct(t *testing.T) {
	echo := startEchoServer(t)
	dial, err := BuildProxyDialContext("", nil)
	if err != nil {
		t.Fatalf("BuildProxyDialContext: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", echo)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	assertEcho(t, conn, "direct\n")
}

func TestBuildProxyDialContext_HTTPConnect(t *testing.T) {
	echo := startEchoServer(t)
	var mu sync.Mutex
	var recorded []connectRequest
	proxyAddr := startFakeConnectProxy(t, "200 Connection established", &recorded, &mu)

	dial, err := BuildProxyDialContext("http://user:pa55@"+proxyAddr, nil)
	if err != nil {
		t.Fatalf("BuildProxyDialContext: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", echo)
	if err != nil {
		t.Fatalf("dial through proxy: %v", err)
	}
	defer func() { _ = conn.Close() }()
	assertEcho(t, conn, "tunnelled\n")

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 1 {
		t.Fatalf("proxy saw %d CONNECT requests, want 1", len(recorded))
	}
	if recorded[0].target != echo {
		t.Errorf("CONNECT target = %q, want %q", recorded[0].target, echo)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pa55"))
	if recorded[0].auth != wantAuth {
		t.Errorf("Proxy-Authorization = %q, want %q", recorded[0].auth, wantAuth)
	}
}

// TestBuildProxyDialContext_ServerSpeaksFirst covers the case that matters for
// SMTP: the origin greets first, so the proxy's "200" and the origin's "220 …"
// banner routinely arrive in a single read. Those bytes land in the bufio
// reader used to parse the CONNECT response and must be handed to the caller —
// dropping them loses the greeting, and rejecting the tunnel breaks delivery
// outright. (net/http can discard its reader only because it tunnels TLS, where
// the client speaks first.)
func TestBuildProxyDialContext_ServerSpeaksFirst(t *testing.T) {
	const greeting = "220 fake-smtp ESMTP\r\n"

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				reader := bufio.NewReader(c)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						_ = c.Close()
						return
					}
					if strings.TrimRight(line, "\r\n") == "" {
						break
					}
				}
				// 关键：200 与源站问候语在同一个 Write 里发出。
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n" + greeting))
				go func() {
					defer func() { _ = c.Close() }()
					_, _ = io.Copy(c, reader)
				}()
			}(conn)
		}
	}()

	dial, err := BuildProxyDialContext("http://"+ln.Addr().String(), nil)
	if err != nil {
		t.Fatalf("BuildProxyDialContext: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", "smtp.example.com:25")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read greeting: %v", err)
	}
	if got != greeting {
		t.Errorf("greeting = %q, want %q", got, greeting)
	}
}

func TestBuildProxyDialContext_HTTPConnectRefused(t *testing.T) {
	echo := startEchoServer(t)
	var mu sync.Mutex
	var recorded []connectRequest
	proxyAddr := startFakeConnectProxy(t, "403 Forbidden", &recorded, &mu)

	dial, err := BuildProxyDialContext("http://"+proxyAddr, nil)
	if err != nil {
		t.Fatalf("BuildProxyDialContext: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := dial(ctx, "tcp", echo); err == nil {
		t.Fatal("expected error when the proxy refuses CONNECT, got nil")
	} else if !strings.Contains(err.Error(), "403") {
		t.Errorf("error should mention the proxy status, got: %v", err)
	}
}

// TestBuildProxyDialContext_ContextCancelled covers the watchdog that aborts a
// CONNECT handshake against a proxy that accepts the TCP connection and then
// goes silent — without it the dial would hang until the OS timeout.
func TestBuildProxyDialContext_ContextCancelled(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var accepted []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range accepted {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// 接了就不说话，模拟黑洞代理。
			mu.Lock()
			accepted = append(accepted, conn)
			mu.Unlock()
		}
	}()

	dial, err := BuildProxyDialContext("http://"+ln.Addr().String(), nil)
	if err != nil {
		t.Fatalf("BuildProxyDialContext: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := dial(ctx, "tcp", "192.0.2.1:25"); err == nil {
		t.Fatal("expected error from a silent proxy, got nil")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("dial took %v, context deadline should have aborted it", elapsed)
	}
}

// TestBuildProxyDialContext_TLSWrap covers the implicit-TLS path used by
// smtp_ssl = true: the handshake must happen on top of the dialled connection —
// including inside a CONNECT tunnel — because go-mail stops wrapping TLS itself
// as soon as a custom DialContextFunc is installed.
func TestBuildProxyDialContext_TLSWrap(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	defer server.Close()
	serverAddr := strings.TrimPrefix(server.URL, "https://")

	proxyAddr := startFakeConnectProxy(t, "200 Connection established", nil, nil)

	for _, tt := range []struct {
		name  string
		proxy string
	}{
		{"direct", ""},
		{"through CONNECT tunnel", "http://" + proxyAddr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dial, err := BuildProxyDialContext(tt.proxy, &tls.Config{InsecureSkipVerify: true})
			if err != nil {
				t.Fatalf("BuildProxyDialContext: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := dial(ctx, "tcp", serverAddr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer func() { _ = conn.Close() }()
			if _, ok := conn.(*tls.Conn); !ok {
				t.Fatalf("connection is %T, want *tls.Conn", conn)
			}
			if _, err := conn.Write([]byte("GET / HTTP/1.0\r\n\r\n")); err != nil {
				t.Fatalf("write: %v", err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			response, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !strings.Contains(string(response), "hello") {
				t.Errorf("response = %q, want it to contain \"hello\"", response)
			}
		})
	}
}

func TestBuildProxyDialContext_Schemes(t *testing.T) {
	if _, err := BuildProxyDialContext("socks5://127.0.0.1:1080", nil); err != nil {
		t.Errorf("socks5 should be supported, got: %v", err)
	}
	if _, err := BuildProxyDialContext("ftp://127.0.0.1:21", nil); err == nil {
		t.Error("expected error for unsupported scheme, got nil")
	}
}

func TestRedactProxyForLog(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", "direct"},
		{"socks5://user:pass@127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"http://proxy.example.com:8080", "http://proxy.example.com:8080"},
	}
	for _, tt := range tests {
		if got := RedactProxyForLog(tt.input); got != tt.want {
			t.Errorf("RedactProxyForLog(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func assertEcho(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write: %v", err)
	}
	echoed, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if echoed != payload {
		t.Errorf("echoed %q, want %q", echoed, payload)
	}
}
