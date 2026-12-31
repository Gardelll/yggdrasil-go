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

package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"yggdrasil-go/dto"
	"yggdrasil-go/service"
)

// fakeUpstreamService is a minimal IUpstreamService stub used by these tests.
// Only GetPublicKeys is exercised; the other methods are no-ops.
type fakeUpstreamService struct {
	mu             sync.Mutex
	callCount      int32
	failFirstN     int32 // number of leading calls that return an error
	publicKeysResp *dto.PublicKeysResponse
	publicKeysErr  error
	delayPerCall   time.Duration
}

func (f *fakeUpstreamService) LookupProfile(ctx context.Context, profileID string, unsigned bool) (*dto.UpstreamProfileResponse, error) {
	return nil, nil
}
func (f *fakeUpstreamService) LookupByName(ctx context.Context, username string) (*dto.UpstreamProfileResponse, error) {
	return nil, nil
}
func (f *fakeUpstreamService) LookupByUUID(ctx context.Context, uuid string) (*dto.UpstreamProfileResponse, error) {
	return nil, nil
}
func (f *fakeUpstreamService) LookupBulkProfiles(ctx context.Context, usernames []string) ([]*dto.ProfileResponse, error) {
	return nil, nil
}
func (f *fakeUpstreamService) VerifySession(ctx context.Context, accessToken, selectedProfile, serverId string) error {
	return nil
}
func (f *fakeUpstreamService) HasJoined(ctx context.Context, username, serverId string, ipAddress *string) (*dto.JoinedResponse, error) {
	return nil, nil
}
func (f *fakeUpstreamService) GetUpstreamStatus() map[string]*service.UpstreamStatusInfo {
	return nil
}

func (f *fakeUpstreamService) GetPublicKeys(ctx context.Context) (*dto.PublicKeysResponse, error) {
	n := atomic.AddInt32(&f.callCount, 1)
	if f.delayPerCall > 0 {
		// 用 select 而不是裸 Sleep：真实上游客户端是尊重 context 的，
		// stub 也必须如此，否则「调用方 context 被取消」这类用例根本测不出来。
		select {
		case <-time.After(f.delayPerCall):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n <= f.failFirstN {
		if f.publicKeysErr != nil {
			return nil, f.publicKeysErr
		}
		return nil, errors.New("transient upstream failure")
	}
	return f.publicKeysResp, nil
}

func (f *fakeUpstreamService) Calls() int32 {
	return atomic.LoadInt32(&f.callCount)
}

// validMeta returns a server meta with a PEM-encoded "public key" suitable for
// constructing the home router. The PEM body content is irrelevant for these
// tests because we exercise the upstream path, not the local key value.
func validMeta() *dto.ServerMeta {
	return &dto.ServerMeta{
		SignaturePublickey: "-----BEGIN PUBLIC KEY-----\nQUFBQQ==\n-----END PUBLIC KEY-----\n",
	}
}

func newRecorderCtx() (*httptest.ResponseRecorder, *gin.Context) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/publickeys", nil)
	c.Request = req
	return w, c
}

// TestPublicKeys_DoesNotCacheUpstreamFailure verifies that when the upstream
// fails on the first call but succeeds on the second, the handler retries
// upstream rather than serving a stale "local-only" cached response.
func TestPublicKeys_DoesNotCacheUpstreamFailure(t *testing.T) {
	fake := &fakeUpstreamService{
		failFirstN: 1,
		publicKeysResp: &dto.PublicKeysResponse{
			ProfilePropertyKeys: []dto.PublicKeyItem{
				{PublicKey: "UPSTREAM-PROFILE-KEY"},
			},
			PlayerCertificateKeys: []dto.PublicKeyItem{
				{PublicKey: "UPSTREAM-PLAYER-KEY"},
			},
		},
	}

	h, err := NewHomeRouter(validMeta(), fake)
	if err != nil {
		t.Fatalf("NewHomeRouter returned error: %v", err)
	}

	// First call: upstream fails. The handler should still return our local key
	// but must NOT permanently cache this degraded response.
	w1, c1 := newRecorderCtx()
	h.PublicKeys(c1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first call status = %d, want 200", w1.Code)
	}

	// Second call: upstream now succeeds. The handler MUST retry upstream and
	// include UPSTREAM-PROFILE-KEY in the response.
	w2, c2 := newRecorderCtx()
	h.PublicKeys(c2)
	if w2.Code != http.StatusOK {
		t.Fatalf("second call status = %d, want 200", w2.Code)
	}

	var body dto.PublicKeys
	if err := json.Unmarshal(w2.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode second response: %v", err)
	}

	found := false
	for _, k := range body.ProfilePropertyKeys {
		if k.PublicKey == "UPSTREAM-PROFILE-KEY" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("second response missing upstream key, got %+v", body)
	}

	if got := fake.Calls(); got < 2 {
		t.Fatalf("expected at least 2 upstream calls, got %d (handler cached the failed response)", got)
	}
}

// TestPublicKeys_CachesUpstreamSuccess verifies that a successful upstream
// response is cached (no duplicate upstream call on the immediately
// following request).
func TestPublicKeys_CachesUpstreamSuccess(t *testing.T) {
	fake := &fakeUpstreamService{
		publicKeysResp: &dto.PublicKeysResponse{
			ProfilePropertyKeys: []dto.PublicKeyItem{
				{PublicKey: "UPSTREAM-PROFILE-KEY"},
			},
		},
	}
	h, err := NewHomeRouter(validMeta(), fake)
	if err != nil {
		t.Fatalf("NewHomeRouter returned error: %v", err)
	}

	for i := 0; i < 3; i++ {
		w, c := newRecorderCtx()
		h.PublicKeys(c)
		if w.Code != http.StatusOK {
			t.Fatalf("call %d status = %d", i, w.Code)
		}
	}
	if got := fake.Calls(); got != 1 {
		t.Fatalf("expected exactly 1 upstream call (cached), got %d", got)
	}
}

// TestPublicKeys_ConcurrentNoRace exercises the handler from multiple
// goroutines. Combined with `go test -race`, this catches the unsynchronized
// access to cachedPubKey.
func TestPublicKeys_ConcurrentNoRace(t *testing.T) {
	fake := &fakeUpstreamService{
		publicKeysResp: &dto.PublicKeysResponse{
			ProfilePropertyKeys: []dto.PublicKeyItem{
				{PublicKey: "UPSTREAM-PROFILE-KEY"},
			},
		},
		delayPerCall: 5 * time.Millisecond,
	}
	h, err := NewHomeRouter(validMeta(), fake)
	if err != nil {
		t.Fatalf("NewHomeRouter returned error: %v", err)
	}

	const goroutines = 16
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			w, c := newRecorderCtx()
			h.PublicKeys(c)
			if w.Code != http.StatusOK {
				t.Errorf("status = %d", w.Code)
			}
		}()
	}
	wg.Wait()
}

// TestNewHomeRouter_BadPem 验证当 meta.SignaturePublickey 不是有效 PEM 时，
// NewHomeRouter 必须返回 error 而非 panic（pem.Decode 返回 nil 解引用）。
// 修复前：构造时立即 panic on nil pointer dereference。
// 修复后：返回 error，调用方可以优雅退出或回退。
func TestNewHomeRouter_BadPem(t *testing.T) {
	cases := []struct {
		name string
		key  string
	}{
		{"empty", ""},
		{"garbage", "garbage"},
		{"truncated", "-----BEGIN PUBLIC KEY-----\nQUFB"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("NewHomeRouter panicked on bad PEM (%q): %v", tc.key, r)
				}
			}()
			meta := &dto.ServerMeta{SignaturePublickey: tc.key}
			h, err := NewHomeRouter(meta, nil)
			if err == nil {
				t.Fatalf("NewHomeRouter(%q) = (%v, nil), want non-nil error", tc.key, h)
			}
			if h != nil {
				t.Fatalf("NewHomeRouter(%q) returned non-nil router with error %v", tc.key, err)
			}
		})
	}
}

// TestPublicKeys_UpstreamFetchSurvivesClientDisconnect covers the singleflight
// leader's context leaking into the shared upstream call: the request that wins
// the token also owns the context, so if that one client disconnects (or its own
// deadline fires) mid-flight, the upstream fetch is cancelled, nothing is cached
// and every request parked behind it gets the degraded local-key-only payload —
// leaving Minecraft clients unable to verify upstream-signed player certificates.
// The fetch must therefore run on a context detached from the caller.
func TestPublicKeys_UpstreamFetchSurvivesClientDisconnect(t *testing.T) {
	fake := &fakeUpstreamService{
		delayPerCall: 150 * time.Millisecond,
		publicKeysResp: &dto.PublicKeysResponse{
			ProfilePropertyKeys: []dto.PublicKeyItem{
				{PublicKey: "UPSTREAM-PROFILE-KEY"},
			},
			PlayerCertificateKeys: []dto.PublicKeyItem{
				{PublicKey: "UPSTREAM-PLAYER-KEY"},
			},
		},
	}

	h, err := NewHomeRouter(validMeta(), fake)
	if err != nil {
		t.Fatalf("NewHomeRouter returned error: %v", err)
	}

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", "/publickeys", nil)
	c.Request = req

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.PublicKeys(c)
	}()
	// 让 handler 进入上游调用后再"断线"。
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	var payload dto.PublicKeys
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v (body=%s)", err, w.Body.String())
	}
	found := false
	for _, key := range payload.ProfilePropertyKeys {
		if key.PublicKey == "UPSTREAM-PROFILE-KEY" {
			found = true
		}
	}
	if !found {
		t.Errorf("upstream key missing after client disconnect; response = %s", w.Body.String())
	}

	// 结果应当已入缓存：再来一个请求不该再打上游。
	_, c2 := newRecorderCtx()
	h.PublicKeys(c2)
	if calls := fake.Calls(); calls != 1 {
		t.Errorf("upstream called %d times, want 1 (result should have been cached)", calls)
	}
}
