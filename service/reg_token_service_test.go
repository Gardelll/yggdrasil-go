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

package service

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/model"
)

// decodeQuotedPrintableBody returns the body portion of a fake-SMTP captured
// message (everything after the first blank line) with quoted-printable soft
// line breaks and "=XX" escapes decoded back into the literal bytes the
// recipient would actually see. Without this, assertions like
// strings.Contains(body, "My Yggdrasil") fail because go-mail's default
// Content-Transfer-Encoding wraps lines as `My =\n` and re-encodes `=` as
// `=3D` — both invisible to a real reader.
func decodeQuotedPrintableBody(t *testing.T, raw string) string {
	t.Helper()
	idx := strings.Index(raw, "\n\n")
	body := raw
	if idx >= 0 {
		body = raw[idx+2:]
	}
	r := quotedprintable.NewReader(strings.NewReader(body))
	decoded, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("decode quoted-printable: %v", err)
	}
	return string(decoded)
}

// startFakeSMTPServer 启动一个最小化的、不支持 AUTH/STARTTLS 的 SMTP 服务器，
// 用于覆盖 reg_token_service 与本地纯文本中继互操作的回归测试。
//
// 它只实现 EHLO/MAIL/RCPT/DATA/QUIT，宣告的扩展里 *不* 包含 AUTH 与 STARTTLS。
// 调用方传入的 received 切片会在每收到一封完整邮件的 DATA 后追加邮件正文。
//
// 返回 (addr, port, stopFn)。stopFn 安全可多次调用。
func startFakeSMTPServer(t *testing.T, received *[]string, mu *sync.Mutex) (string, int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	var portNum int
	for _, c := range port {
		portNum = portNum*10 + int(c-'0')
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				r := bufio.NewReader(c)
				w := bufio.NewWriter(c)
				write := func(s string) {
					_, _ = w.WriteString(s + "\r\n")
					_ = w.Flush()
				}
				write("220 fake-smtp ESMTP")
				var inData bool
				var dataBuf strings.Builder
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					if inData {
						if line == "." {
							inData = false
							mu.Lock()
							*received = append(*received, dataBuf.String())
							mu.Unlock()
							dataBuf.Reset()
							write("250 2.0.0 OK")
							continue
						}
						dataBuf.WriteString(line)
						dataBuf.WriteString("\n")
						continue
					}
					cmd := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
					switch cmd {
					case "EHLO", "HELO":
						// 故意不通告 AUTH / STARTTLS — 这就是"本地中继"的形态。
						write("250-fake-smtp")
						write("250-PIPELINING")
						write("250 8BITMIME")
					case "MAIL":
						write("250 2.1.0 Sender OK")
					case "RCPT":
						write("250 2.1.5 Recipient OK")
					case "DATA":
						write("354 End data with <CR><LF>.<CR><LF>")
						inData = true
					case "QUIT":
						write("221 2.0.0 Bye")
						return
					case "NOOP":
						write("250 2.0.0 OK")
					case "RSET":
						write("250 2.0.0 OK")
					default:
						write("502 5.5.2 command not implemented")
					}
				}
			}(conn)
		}
	}()
	stop := func() {
		select {
		case <-done:
			return
		default:
		}
		close(done)
		_ = ln.Close()
		wg.Wait()
	}
	_ = host
	return "127.0.0.1", portNum, stop
}

func TestRemoveHtmlComments(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "单行注释",
			input:    "<div><!-- This is a comment -->Hello</div>",
			expected: "<div>Hello</div>",
		},
		{
			name: "多行注释",
			input: `<div>
<!-- This is a 
multi-line comment -->
Hello</div>`,
			expected: `<div>

Hello</div>`,
		},
		{
			name:     "多个注释",
			input:    "<!-- comment1 --><p>Text</p><!-- comment2 -->",
			expected: "<p>Text</p>",
		},
		{
			name:     "嵌套标签中的注释",
			input:    "<html><!-- head comment --><body><!-- body comment -->Content</body></html>",
			expected: "<html><body>Content</body></html>",
		},
		{
			name:     "无注释",
			input:    "<div>No comments here</div>",
			expected: "<div>No comments here</div>",
		},
		{
			name:     "空字符串",
			input:    "",
			expected: "",
		},
		{
			name:     "仅注释",
			input:    "<!-- Only comment -->",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := removeHtmlComments(tt.input)
			if result != tt.expected {
				t.Errorf("removeHtmlComments() = %q, want %q", result, tt.expected)
			}
		})
	}
}

// TestRegTokenTTLConstantMatchesModel 确保 service 层 TTL 与 model.RegToken.IsValid
// 中使用的过期窗口完全一致，避免两边漂移导致缓存仍存活但 IsValid 返回 false 的不一致。
func TestRegTokenTTLConstantMatchesModel(t *testing.T) {
	if regTokenTTL != 10*time.Minute {
		t.Fatalf("regTokenTTL = %v, want 10m to match model.RegToken.IsValid", regTokenTTL)
	}
}

// TestRegTokenCacheRespectsTTL 通过对底层 MemoryCache 复现 bug：
// 当 TTL=0 时（修复前的代码），过期 entry 永远不会被回收；
// 当 TTL=regTokenTTL 时（修复后的代码），过期后 Get 不再返回。
func TestRegTokenCacheRespectsTTL(t *testing.T) {
	c := cache.NewMemoryCache[model.RegToken](16)
	token := model.NewRegToken("x@y.com")

	// 模拟"已过期"：把 CreatedAt 拨到 20 分钟前
	token.CreatedAt = time.Now().Add(-20 * time.Minute).UnixMilli()
	if token.IsValid() {
		t.Fatal("token should be invalid after 20 minutes")
	}

	// 用 1 纳秒 TTL 模拟"已超时"以保持测试无需 sleep；
	// 该断言保护的是：service 层必须传一个 >0 的 TTL，过期后 Get 应当返回 false。
	if err := c.Set(token.AccessToken, token, time.Nanosecond); err != nil {
		t.Fatalf("Set returned error: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, ok := c.Get(token.AccessToken); ok {
		t.Fatal("expected entry to be expired after TTL elapsed, but Get returned ok=true")
	}

	// 反向验证 TTL=0 = 无过期（这是修复前 bug 的根因）。
	_ = c.Set("no-ttl", token, 0)
	time.Sleep(2 * time.Millisecond)
	if _, ok := c.Get("no-ttl"); !ok {
		t.Fatal("MemoryCache TTL=0 contract changed: entry should live forever; " +
			"if this assertion fails, regTokenTTL no longer needs to be >0")
	}
}

// TestVerifyTokenRejectsCrossTypeUse covers a confused-deputy bug where the
// same opaque token issued for, say, RegisterToken could be passed to the
// password-reset endpoint (or vice versa). Both paths call VerifyToken with
// only the access token, and prior to the fix the service stored no type
// information on the cached entry, so any in-cache token was considered
// valid for any operation.
func TestVerifyTokenRejectsCrossTypeUse(t *testing.T) {
	tokenCache := cache.NewCache[model.RegToken](nil, "reg_token_test", 1024)
	svc := NewRegTokenService(tokenCache, &SmtpConfig{Enabled: false})

	// Mint a register-type token directly into the cache (mimicking what
	// SendTokenEmail does internally, without going through SMTP).
	token := model.NewRegToken("alice@example.com")
	token.Type = uint(RegisterToken)
	if err := tokenCache.Set(token.AccessToken, token, regTokenTTL); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Verifying with the matching type must succeed.
	if email, err := svc.VerifyToken(token.AccessToken, RegisterToken); err != nil {
		t.Fatalf("expected register-token verification to succeed, got err=%v", err)
	} else if email != "alice@example.com" {
		t.Fatalf("expected email alice@example.com, got %q", email)
	}

	// Re-mint a register token (the prior call consumed the first one).
	token2 := model.NewRegToken("alice@example.com")
	token2.Type = uint(RegisterToken)
	if err := tokenCache.Set(token2.AccessToken, token2, regTokenTTL); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Verifying with the wrong type must fail without consuming the token.
	if _, err := svc.VerifyToken(token2.AccessToken, ResetPasswordToken); err == nil {
		t.Fatal("expected register token to be rejected when verified as reset token, got nil error")
	}
	if _, err := svc.VerifyToken(token2.AccessToken, RegisterToken); err != nil {
		t.Fatalf("rejection with the wrong type consumed the token: %v", err)
	}
}

type synchronizedRegTokenReads struct {
	cache.Cache[model.RegToken]
	read         chan struct{}
	continueRead chan struct{}
}

func (c synchronizedRegTokenReads) Get(key string) (model.RegToken, bool) {
	token, ok := c.Cache.Get(key)
	c.read <- struct{}{}
	<-c.continueRead
	return token, ok
}

func TestVerifyTokenCanOnlyBeConsumedOnce(t *testing.T) {
	shared := synchronizedRegTokenReads{
		Cache:        cache.NewMemoryCache[model.RegToken](16),
		read:         make(chan struct{}, 2),
		continueRead: make(chan struct{}),
	}
	token := model.NewRegToken("alice@example.com")
	token.Type = uint(ResetPasswordToken)
	if err := shared.Set(token.AccessToken, token, regTokenTTL); err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { close(shared.continueRead) })
	defer release()
	type verification struct {
		email string
		err   error
	}
	results := make(chan verification, 2)
	for range 2 {
		svc := NewRegTokenService(shared, &SmtpConfig{})
		go func() {
			email, err := svc.VerifyToken(token.AccessToken, ResetPasswordToken)
			results <- verification{email, err}
		}()
	}
	deadline := time.After(2 * time.Second)
	for range 2 {
		select {
		case <-shared.read:
		case <-deadline:
			t.Fatal("both service instances did not reach the shared cache")
		}
	}
	release()
	var successes int
	for range 2 {
		result := <-results
		if result.err == nil {
			successes++
			if result.email != token.Email {
				t.Errorf("verified email = %q, want %q", result.email, token.Email)
			}
		}
	}
	if successes != 1 {
		t.Fatalf("successful verifications = %d, want one", successes)
	}
}

type failingEmailTokenCache struct {
	cache.Cache[model.RegToken]
	err error
}

func (c failingEmailTokenCache) Set(string, model.RegToken, time.Duration) error {
	return c.err
}

func TestSendTokenEmailStopsWhenTokenCannotBeStored(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
	)
	host, port, stop := startFakeSMTPServer(t, &received, &mu)
	defer stop()
	writeFailure := errors.New("synthetic cache write failure")
	tokenCache := failingEmailTokenCache{Cache: cache.NewMemoryCache[model.RegToken](16), err: writeFailure}
	svc := NewRegTokenService(tokenCache, &SmtpConfig{
		Enabled:          true,
		SmtpServer:       host,
		SmtpPort:         port,
		EmailFrom:        "noreply@example.com",
		RegisterTemplate: `TOKEN={{.AccessToken}}`,
	})
	if err := svc.SendTokenEmail(RegisterToken, "alice@example.com", 0); !errors.Is(err, writeFailure) {
		t.Errorf("send returned %v, want the cache write error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 0 {
		t.Errorf("SMTP received %d messages after cache write failure", len(received))
	}
}

// TestSendTokenEmailWorksAgainstNoAuthSMTPServer 覆盖一个真实世界的常见配置：
// SMTP 服务器在 localhost / 内部网络上以纯文本运行，既不支持 AUTH 也不支持
// STARTTLS（小型自托管 / Docker mailpit 等都是这种形态）。修复前，无论用户
// 是否在 config 里配置了凭据，reg_token_service 都会硬编码
// WithSMTPAuth(SMTPAuthPlain)，于是 go-mail 在 EHLO 后发现服务器没有通告
// AUTH 扩展，直接返回 "server does not support SMTP AUTH"，邮件永远发不出去；
// Register 也会因为 SendEmail 的错误被静默吞掉而保持 EmailVerified=false。
//
// 修复后：smtp_user 为空时不再启用 AUTH，且 TLS 策略放宽为 opportunistic，
// 这样在不需要保护凭据的场景里能与纯文本中继互通。
func TestSendTokenEmailWorksAgainstNoAuthSMTPServer(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
	)
	addr, port, stop := startFakeSMTPServer(t, &received, &mu)
	defer stop()

	tokenCache := cache.NewCache[model.RegToken](nil, "reg_token_test", 1024)
	svc := NewRegTokenService(tokenCache, &SmtpConfig{
		Enabled:               true,
		SmtpServer:            addr,
		SmtpPort:              port,
		SmtpSsl:               false,
		SmtpUser:              "", // 关键：空凭据 → 不应启用 AUTH
		SmtpPassword:          "",
		EmailFrom:             "noreply@example.com",
		TitlePrefix:           "[Test]",
		RegisterTemplate:      `TOKEN={{.AccessToken}}`,
		ResetPasswordTemplate: `RESET={{.AccessToken}}`,
	})

	if err := svc.SendTokenEmail(RegisterToken, "alice@example.com", 0); err != nil {
		t.Fatalf("expected SendTokenEmail to succeed against a no-AUTH SMTP server, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) == 0 {
		t.Fatal("fake SMTP server did not receive any message")
	}
	if !strings.Contains(received[0], "TOKEN=") {
		t.Errorf("delivered message missing TOKEN= line, got: %q", received[0])
	}
}

// TestSendTokenEmailRendersServerNameAndSkinRootUrl covers a real-world break:
// the shipped templates under templates/email_*.html reference {{.ServerName}}
// and {{.SkinRootUrl}}, but SendTokenEmail used to pass a bare model.RegToken
// (which only has CreatedAt/AccessToken/Email/Type) as template data. Result:
// any operator who left the default register_template_file / reset_password_template_file
// pointing at the bundled HTML hit `template: ... can't evaluate field ServerName
// in type model.RegToken`. Register also swallowed the error, so the breakage
// was invisible — users just got stuck at EmailVerified=false with no signal.
//
// The fix wires ServerName / SkinRootUrl through SmtpConfig and exposes them
// on the template data struct alongside AccessToken / Email.
func TestSendTokenEmailRendersServerNameAndSkinRootUrl(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
	)
	addr, port, stop := startFakeSMTPServer(t, &received, &mu)
	defer stop()

	tokenCache := cache.NewCache[model.RegToken](nil, "reg_token_test", 1024)
	svc := NewRegTokenService(tokenCache, &SmtpConfig{
		Enabled:               true,
		SmtpServer:            addr,
		SmtpPort:              port,
		SmtpSsl:               false,
		EmailFrom:             "noreply@example.com",
		TitlePrefix:           "[Test]",
		ServerName:            "My Yggdrasil",
		SkinRootUrl:           "https://auth.example.com",
		RegisterTemplate:      `SRV={{.ServerName}};URL={{.SkinRootUrl}};TOK={{.AccessToken}};MAIL={{.Email}}`,
		ResetPasswordTemplate: `RESET={{.AccessToken}}`,
	})

	if err := svc.SendTokenEmail(RegisterToken, "alice@example.com", 0); err != nil {
		t.Fatalf("SendTokenEmail returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) == 0 {
		t.Fatal("fake SMTP server did not receive any message")
	}
	body := decodeQuotedPrintableBody(t, received[0])

	for _, want := range []string{
		"SRV=My Yggdrasil",
		"URL=https://auth.example.com",
		"MAIL=alice@example.com",
		"TOK=", // the random token itself
	} {
		if !strings.Contains(body, want) {
			t.Errorf("delivered message missing %q, got: %q", want, body)
		}
	}
}

// TestSendTokenEmailRendersBundledRegisterTemplate is an integration-flavored
// regression test that loads the actual templates/email_register.html the
// project ships with and verifies SendTokenEmail can render it end-to-end.
// Without the ServerName/SkinRootUrl wiring this test fails at template
// execution time with `can't evaluate field ServerName in type model.RegToken`.
func TestSendTokenEmailRendersBundledRegisterTemplate(t *testing.T) {
	tplBytes, err := os.ReadFile(filepath.Join("..", "templates", "email_register.html"))
	if err != nil {
		t.Fatalf("read bundled template: %v", err)
	}

	var (
		mu       sync.Mutex
		received []string
	)
	addr, port, stop := startFakeSMTPServer(t, &received, &mu)
	defer stop()

	tokenCache := cache.NewCache[model.RegToken](nil, "reg_token_test", 1024)
	svc := NewRegTokenService(tokenCache, &SmtpConfig{
		Enabled:               true,
		SmtpServer:            addr,
		SmtpPort:              port,
		EmailFrom:             "noreply@example.com",
		TitlePrefix:           "[Test]",
		ServerName:            "My Yggdrasil",
		SkinRootUrl:           "https://auth.example.com",
		RegisterTemplate:      string(tplBytes),
		ResetPasswordTemplate: `unused`,
	})

	if err := svc.SendTokenEmail(RegisterToken, "alice@example.com", 0); err != nil {
		t.Fatalf("SendTokenEmail with bundled template returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) == 0 {
		t.Fatal("fake SMTP server did not receive any message")
	}
	body := decodeQuotedPrintableBody(t, received[0])

	if !strings.Contains(body, "在 My Yggdrasil 申请创建账户") {
		t.Errorf("bundled register template did not render ServerName; body=%q", body)
	}
	if !strings.Contains(body, "https://auth.example.com/profile/#emailVerifyToken=") {
		t.Errorf("bundled register template did not render SkinRootUrl+AccessToken link; body=%q", body)
	}
}

func TestRemoveHtmlCommentsPreservesTemplateVariables(t *testing.T) {
	input := `<!DOCTYPE html>
<html>
<!-- This is a comment -->
<body>
<!-- Another comment -->
<div>Hello {{.Name}}</div>
<!-- End comment -->
</body>
</html>`

	result := removeHtmlComments(input)

	// 应该移除所有注释
	if strings.Contains(result, "<!--") || strings.Contains(result, "-->") {
		t.Error("Comments were not removed")
	}

	// 应该保留模板变量
	if !strings.Contains(result, "{{.Name}}") {
		t.Error("Template variables were not preserved")
	}

	// 应该保留HTML结构
	if !strings.Contains(result, "<body>") || !strings.Contains(result, "</body>") {
		t.Error("HTML structure was not preserved")
	}
}

// startFakeConnectProxy 启动一个只实现 CONNECT 的最小 HTTP 代理：记录每次隧道
// 的目标地址，回 200 之后把两端字节流对拷起来。用于验证发信确实经过了代理，
// 而不是绕过代理直连 SMTP 服务器。
func startFakeConnectProxy(t *testing.T, targets *[]string, mu *sync.Mutex) string {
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
				if len(fields) < 2 || fields[0] != "CONNECT" {
					_, _ = client.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
					_ = client.Close()
					return
				}
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						_ = client.Close()
						return
					}
					if strings.TrimRight(line, "\r\n") == "" {
						break
					}
				}
				mu.Lock()
				*targets = append(*targets, fields[1])
				mu.Unlock()

				upstream, err := net.Dial("tcp", fields[1])
				if err != nil {
					_, _ = client.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					_ = client.Close()
					return
				}
				// 故意把 200 和源站的 "220 ..." 问候语合并成一次写入。SMTP 是
				// 服务端先说话的协议，真实代理下这两段本来就常常落在客户端的
				// 同一个 read 里；拨号实现必须把读多出来的字节交还给 go-mail，
				// 否则问候语丢失（或连接被判为异常）导致邮件永远发不出去。
				_ = upstream.SetReadDeadline(time.Now().Add(5 * time.Second))
				banner := make([]byte, 512)
				n, _ := upstream.Read(banner)
				_ = upstream.SetReadDeadline(time.Time{})
				_, _ = client.Write(append([]byte("HTTP/1.1 200 Connection established\r\n\r\n"), banner[:n]...))
				go func() {
					defer func() { _ = upstream.Close() }()
					_, _ = io.Copy(upstream, reader)
				}()
				go func() {
					defer func() { _ = client.Close() }()
					_, _ = io.Copy(client, upstream)
				}()
			}(conn)
		}
	}()

	return ln.Addr().String()
}

// TestSendTokenEmailThroughHTTPProxy 验证 [smtp] proxy / SMTP_PROXY 生效：
// 发信要经 CONNECT 隧道抵达 SMTP 服务器，而不是直连。go-mail 自己只认 HTTP(S)
// 之外一无所知的 DialContextFunc，这里连带覆盖 util.BuildProxyDialContext 与
// go-mail 的接线是否匹配。
func TestSendTokenEmailThroughHTTPProxy(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
	)
	addr, port, stop := startFakeSMTPServer(t, &received, &mu)
	defer stop()

	var (
		proxyMu sync.Mutex
		targets []string
	)
	proxyAddr := startFakeConnectProxy(t, &targets, &proxyMu)

	tokenCache := cache.NewCache[model.RegToken](nil, "reg_token_proxy_test", 1024)
	svc := NewRegTokenService(tokenCache, &SmtpConfig{
		Enabled:               true,
		SmtpServer:            addr,
		SmtpPort:              port,
		SmtpSsl:               false,
		Proxy:                 "http://" + proxyAddr,
		EmailFrom:             "noreply@example.com",
		TitlePrefix:           "[Test]",
		RegisterTemplate:      `TOKEN={{.AccessToken}}`,
		ResetPasswordTemplate: `RESET={{.AccessToken}}`,
	})

	if err := svc.SendTokenEmail(RegisterToken, "alice@example.com", 0); err != nil {
		t.Fatalf("SendTokenEmail through proxy failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) == 0 {
		t.Fatal("fake SMTP server did not receive any message")
	}
	if !strings.Contains(received[0], "TOKEN=") {
		t.Errorf("delivered message missing TOKEN= line, got: %q", received[0])
	}

	proxyMu.Lock()
	defer proxyMu.Unlock()
	wantTarget := net.JoinHostPort(addr, strconv.Itoa(port))
	if len(targets) != 1 || targets[0] != wantTarget {
		t.Errorf("proxy tunnels = %v, want exactly one CONNECT to %s", targets, wantTarget)
	}
}

// TestSendTokenEmailReportsBrokenProxy 验证代理不可达时 SendTokenEmail 会把错误
// 回传给调用方（而不是静默失败），并且错误里带得上代理地址，方便运营方定位。
func TestSendTokenEmailReportsBrokenProxy(t *testing.T) {
	var (
		mu       sync.Mutex
		received []string
	)
	addr, port, stop := startFakeSMTPServer(t, &received, &mu)
	defer stop()

	// 监听后立刻关闭，得到一个必定连不上的地址。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadProxy := ln.Addr().String()
	_ = ln.Close()

	tokenCache := cache.NewCache[model.RegToken](nil, "reg_token_proxy_err_test", 1024)
	svc := NewRegTokenService(tokenCache, &SmtpConfig{
		Enabled:               true,
		SmtpServer:            addr,
		SmtpPort:              port,
		Proxy:                 "http://" + deadProxy,
		EmailFrom:             "noreply@example.com",
		TitlePrefix:           "[Test]",
		RegisterTemplate:      `TOKEN={{.AccessToken}}`,
		ResetPasswordTemplate: `RESET={{.AccessToken}}`,
	})

	if err := svc.SendTokenEmail(RegisterToken, "alice@example.com", 0); err == nil {
		t.Fatal("expected an error when the proxy is unreachable, got nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 0 {
		t.Errorf("mail must not reach the server directly when the proxy is down, got %d message(s)", len(received))
	}
}

func TestSendTokenEmailTimesOutWaitingForProxiedGreeting(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	tunnelReady := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil || req.Method != http.MethodConnect {
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		close(tunnelReady)
		// The proxy opened the tunnel, but the upstream never sends an SMTP greeting.
		_, _ = io.Copy(io.Discard, reader)
	}()

	svc := NewRegTokenService(cache.NewCache[model.RegToken](nil, "reg_token_proxy_timeout", 16), &SmtpConfig{
		Enabled:          true,
		SmtpServer:       "smtp.example.com",
		SmtpPort:         587,
		Proxy:            "http://" + listener.Addr().String(),
		EmailFrom:        "noreply@example.com",
		RegisterTemplate: `TOKEN={{.AccessToken}}`,
	}).(*regTokenServiceImpl)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- svc.sendTokenEmail(ctx, RegisterToken, "alice@example.com", 0) }()

	select {
	case err := <-result:
		select {
		case <-tunnelReady:
		default:
			t.Fatalf("send returned before the CONNECT tunnel was established: %v", err)
		}
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("want a socket timeout waiting for the greeting, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send remained blocked after the SMTP deadline")
	}
}
