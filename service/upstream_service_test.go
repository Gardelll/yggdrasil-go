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

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"yggdrasil-go/dto"
	"yggdrasil-go/util"
)

// TestNewUpstreamService_PerUpstreamClient verifies that each upstream gets its own
// *http.Client and that proxy configuration is honored.
func TestNewUpstreamService_PerUpstreamClient(t *testing.T) {
	cfg := &util.UpstreamConfig{
		Services:        []string{"a", "b"},
		PoolSize:        10,
		RetryInterval:   100,
		RecoveryTimeout: 60000,
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "a",
			ProfileURL:      "https://a/profile/{uuid}",
			LookupByNameURL: "https://a/byname/{username}",
			LookupByUUIDURL: "https://a/byuuid/{uuid}",
			BulkLookupURL:   "https://a/bulk",
			HasJoinedURL:    "https://a/hasJoined",
			PublicKeysURL:   "https://a/publickeys",
			Timeout:         10000,
			Proxy:           "",
		},
		{
			Id:              "b",
			ProfileURL:      "https://b/profile/{uuid}",
			LookupByNameURL: "https://b/byname/{username}",
			LookupByUUIDURL: "https://b/byuuid/{uuid}",
			BulkLookupURL:   "https://b/bulk",
			HasJoinedURL:    "https://b/hasJoined",
			PublicKeysURL:   "https://b/publickeys",
			Timeout:         10000,
			Proxy:           "socks5://127.0.0.1:1080",
		},
	}

	svc, err := NewUpstreamService(cfg, upstreams)
	if err != nil {
		t.Fatalf("NewUpstreamService: %v", err)
	}

	impl, ok := svc.(*upstreamService)
	if !ok {
		t.Fatalf("svc is not *upstreamService, got %T", svc)
	}
	stateA := impl.upstreams["a"]
	stateB := impl.upstreams["b"]
	if stateA == nil || stateB == nil {
		t.Fatal("expected both upstreams to be present")
	}
	if stateA.client == nil || stateB.client == nil {
		t.Fatal("each upstream must have its own client")
	}
	if stateA.client == stateB.client {
		t.Error("upstreams should not share the same *http.Client")
	}
	if stateA.Proxy != "" {
		t.Errorf("a.Proxy = %q, want empty", stateA.Proxy)
	}
	if stateB.Proxy != "socks5://127.0.0.1:1080" {
		t.Errorf("b.Proxy = %q, want socks5://127.0.0.1:1080", stateB.Proxy)
	}

	// Verify b's client transport actually has SOCKS5 wiring (DialContext non-nil)
	// — not just that Proxy field was copied.
	trB, ok := stateB.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("stateB.client.Transport is not *http.Transport, got %T", stateB.client.Transport)
	}
	if trB.DialContext == nil {
		t.Error("stateB.client.Transport.DialContext should be set for socks5 proxy")
	}
}

// TestNewUpstreamService_InvalidProxy verifies fail-fast on an invalid proxy URL.
func TestNewUpstreamService_InvalidProxy(t *testing.T) {
	cfg := &util.UpstreamConfig{
		Services:        []string{"a"},
		PoolSize:        10,
		RetryInterval:   100,
		RecoveryTimeout: 60000,
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "a",
			ProfileURL:      "https://a/profile/{uuid}",
			LookupByNameURL: "https://a/byname/{username}",
			LookupByUUIDURL: "https://a/byuuid/{uuid}",
			BulkLookupURL:   "https://a/bulk",
			HasJoinedURL:    "https://a/hasJoined",
			PublicKeysURL:   "https://a/publickeys",
			Timeout:         10000,
			Proxy:           "ftp://nope:21",
		},
	}
	if _, err := NewUpstreamService(cfg, upstreams); err == nil {
		t.Error("expected error for invalid proxy URL, got nil")
	}
}

// TestUpstreamHTTP500MarksUnavailable verifies that a persistently failing
// upstream (returning HTTP 500) is correctly marked as unavailable by the
// circuit breaker. Previously the goroutine in requestAllUpstreams treated
// any non-nil response as success and unconditionally called
// markUpstreamAvailable, so 5xx responses never tripped the breaker.
func TestUpstreamHTTP500MarksUnavailable(t *testing.T) {
	var hits int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	cfg := &util.UpstreamConfig{
		Services:        []string{"bad"},
		PoolSize:        10,
		RetryInterval:   100,
		RecoveryTimeout: 60000,
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "bad",
			ProfileURL:      server.URL + "/profile/{uuid}",
			LookupByNameURL: server.URL + "/byname/{username}",
			LookupByUUIDURL: server.URL + "/byuuid/{uuid}",
			BulkLookupURL:   server.URL + "/bulk",
			HasJoinedURL:    server.URL + "/hasJoined",
			PublicKeysURL:   server.URL + "/publickeys",
			Timeout:         5000,
			Proxy:           "",
		},
	}

	svc, err := NewUpstreamService(cfg, upstreams)
	if err != nil {
		t.Fatalf("NewUpstreamService: %v", err)
	}

	// Trigger a lookup; the upstream returns 500. We don't care about the
	// return value of LookupProfile here, only the resulting circuit state.
	ctx := context.Background()
	_, _ = svc.LookupProfile(ctx, "00000000-0000-0000-0000-000000000000", false)

	if atomic.LoadInt64(&hits) == 0 {
		t.Fatal("expected upstream to be hit at least once")
	}

	statuses := svc.GetUpstreamStatus()
	info, ok := statuses["bad"]
	if !ok {
		t.Fatalf("expected upstream %q in status map, got %v", "bad", statuses)
	}

	if info.Status != string(StatusUnavailable) {
		t.Errorf("upstream status = %q, want %q (HTTP 500 should trip the breaker)",
			info.Status, StatusUnavailable)
	}
	if info.FailureCount == 0 {
		t.Errorf("FailureCount = 0, want > 0 (HTTP 500 should be recorded as a failure)")
	}
	if info.SuccessCount != 0 {
		t.Errorf("SuccessCount = %d, want 0 (HTTP 500 must not be counted as a success)",
			info.SuccessCount)
	}
	if info.TotalRequests == 0 {
		t.Errorf("TotalRequests = 0, want > 0 (the request attempt should be recorded)")
	}
}

func TestHasJoinedUpstreamTimeoutTripsBreaker(t *testing.T) {
	for _, phase := range []string{"before headers", "reading body"} {
		t.Run(phase, func(t *testing.T) {
			var hits atomic.Int32
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if phase == "reading body" {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer slow.Close()
			healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			defer healthy.Close()

			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "slow", HasJoinedURL: slow.URL, Timeout: 200},
				{Id: "healthy", HasJoinedURL: healthy.URL, Timeout: 5000},
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			if profile, err := svc.HasJoined(ctx, "Alice", "test-server", nil); profile != nil || err != ErrAllUpstreamsFailed {
				t.Fatalf("first HasJoined returned (%+v, %v), want an upstream failure", profile, err)
			}
			info := svc.GetUpstreamStatus()["slow"]
			if info.Status != string(StatusUnavailable) || info.FailureCount != 1 || info.TotalRequests != 1 {
				t.Errorf("timed-out upstream status = %+v, want unavailable after one failure", info)
			}
			if profile, err := svc.HasJoined(ctx, "Alice", "test-server", nil); profile != nil || err != nil {
				t.Errorf("second HasJoined returned (%+v, %v), want a miss from the healthy upstream", profile, err)
			}
			if calls := hits.Load(); calls != 1 {
				t.Errorf("timed-out upstream received %d requests, want 1", calls)
			}
		})
	}
}

func TestHasJoinedCallerCancellationDoesNotTripBreaker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 1, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "healthy", HasJoinedURL: server.URL, Timeout: 5000},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc.HasJoined(ctx, "Alice", "test-server", nil)

	info := svc.GetUpstreamStatus()["healthy"]
	if ctx.Err() != context.Canceled || info.Status != string(StatusAvailable) || info.FailureCount != 0 || info.TotalRequests != 1 {
		t.Fatalf("caller cancellation left upstream status %+v, want available with one attempted request", info)
	}
}

func TestHasJoinedNoContentClosesCircuit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/publickeys" {
			_, _ = fmt.Fprint(w, `{"profilePropertyKeys":[{"publicKey":"test-key"}]}`)
			return
		}
		switch calls.Add(1) {
		case 1:
			<-r.Context().Done()
		case 2:
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = fmt.Fprint(w, `{"id":"1234567890abcdef1234567890abcdef","name":"Alice"}`)
		}
	}))
	defer server.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 2, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "provider", HasJoinedURL: server.URL + "/hasJoined", PublicKeysURL: server.URL + "/publickeys", Timeout: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := svc.HasJoined(ctx, "Alice", "test-server", nil); err != ErrAllUpstreamsFailed {
		t.Fatalf("initial lookup returned %v, want timeout failure", err)
	}
	if _, complete, err := svc.GetPublicKeys(ctx); err != nil || !complete {
		t.Fatalf("public key lookup returned (complete=%t, %v), want complete keys", complete, err)
	}
	successesBeforeProbe := svc.GetUpstreamStatus()["provider"].SuccessCount
	if profile, err := svc.HasJoined(ctx, "Alice", "test-server", nil); profile != nil || err != nil {
		t.Fatalf("recovery lookup returned (%+v, %v), want a session miss", profile, err)
	}
	if info := svc.GetUpstreamStatus()["provider"]; info.Status != string(StatusAvailable) || info.SuccessCount != successesBeforeProbe {
		t.Errorf("status after 204 = %+v, want available without increasing successful queries", info)
	}
	profile, err := svc.HasJoined(ctx, "Alice", "test-server", nil)
	if err != nil || profile == nil || profile.Name != "Alice" || calls.Load() != 3 {
		t.Fatalf("lookup after recovery returned (%+v, %v), calls = %d, want a matching profile", profile, err, calls.Load())
	}
}

func TestProfileLookupNoContentClosesCircuit(t *testing.T) {
	const profileID = "1234567890abcdef1234567890abcdef"
	ctx := context.Background()
	tests := []struct {
		name   string
		lookup func(IUpstreamService) (*dto.UpstreamProfileResponse, error)
	}{
		{"profile", func(svc IUpstreamService) (*dto.UpstreamProfileResponse, error) {
			return svc.LookupProfile(ctx, profileID, true)
		}},
		{"name", func(svc IUpstreamService) (*dto.UpstreamProfileResponse, error) {
			return svc.LookupByName(ctx, "Alice")
		}},
		{"UUID", func(svc IUpstreamService) (*dto.UpstreamProfileResponse, error) {
			return svc.LookupByUUID(ctx, profileID)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch calls.Add(1) {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 2:
					w.WriteHeader(http.StatusNoContent)
				default:
					_, _ = fmt.Fprint(w, `{"id":"`+profileID+`","name":"Alice"}`)
				}
			}))
			defer server.Close()

			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 2, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "provider", ProfileURL: server.URL, LookupByNameURL: server.URL, LookupByUUIDURL: server.URL, Timeout: 2000},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tt.lookup(svc); err != ErrAllUpstreamsFailed {
				t.Fatalf("initial lookup error = %v, want upstream failure", err)
			}
			if profile, err := tt.lookup(svc); profile != nil || err != nil {
				t.Fatalf("recovery lookup returned (%+v, %v), want a profile miss", profile, err)
			}
			if info := svc.GetUpstreamStatus()["provider"]; info.Status != string(StatusAvailable) || info.SuccessCount != 0 {
				t.Errorf("status after 204 = %+v, want available with no successful matches", info)
			}
			if profile, err := tt.lookup(svc); err != nil || profile == nil || profile.ID != profileID || calls.Load() != 3 {
				t.Fatalf("lookup after recovery returned (%+v, %v), calls = %d, want a matching profile", profile, err, calls.Load())
			}
		})
	}
}

func TestLookupProfilePreservesConfiguredQueryParameters(t *testing.T) {
	const profileID = "1234567890abcdef1234567890abcdef"
	for _, unsigned := range []bool{false, true} {
		t.Run(strconv.FormatBool(unsigned), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if r.URL.Path != "/profile/"+profileID ||
					!slices.Equal(query["tenant"], []string{"first", "second"}) ||
					!slices.Equal(query["unsigned"], []string{strconv.FormatBool(unsigned)}) {
					t.Errorf("unexpected upstream path and query: %s?%s", r.URL.Path, r.URL.RawQuery)
				}
				_, _ = fmt.Fprint(w, `{"id":"`+profileID+`","name":"Alice"}`)
			}))
			defer server.Close()

			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 1, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "provider", ProfileURL: server.URL + "/profile/{uuid}?tenant=first&tenant=second&unsigned=old&unsigned=older", Timeout: 2000},
			})
			if err != nil {
				t.Fatal(err)
			}
			profile, err := svc.LookupProfile(context.Background(), profileID, unsigned)
			if err != nil || profile == nil || profile.ID != profileID {
				t.Fatalf("lookup returned (%+v, %v), want the requested profile", profile, err)
			}
		})
	}
}

func TestUpstreamBatchDeadlineBoundsPoolWait(t *testing.T) {
	for _, test := range []struct {
		name   string
		budget time.Duration
	}{
		{"already expired", -time.Second},
		{"expires while waiting", 50 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 1, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "provider"},
			})
			if err != nil {
				t.Fatal(err)
			}
			impl := svc.(*upstreamService)
			if err := impl.pool.Acquire(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer impl.pool.Release()

			var callbacks atomic.Int32
			done := make(chan *AggregatedResult, 1)
			go func() {
				req := &UpstreamRequest{Operation: OpHasJoined, AggStrategy: RaceToSuccess, Deadline: time.Now().Add(test.budget)}
				done <- impl.requestAllUpstreams(context.Background(), req, func(context.Context, *UpstreamServiceState) (*UpstreamResponse, error) {
					callbacks.Add(1)
					return &UpstreamResponse{StatusCode: http.StatusNoContent}, nil
				})
			}()
			select {
			case result := <-done:
				if !errors.Is(result.Error, context.DeadlineExceeded) || result.TotalUpstreams != 0 || callbacks.Load() != 0 {
					t.Fatalf("expired batch returned %+v, callbacks = %d, want no upstream dispatch", result, callbacks.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("batch deadline did not stop waiting for a pool permit")
			}
		})
	}
}

func TestUpstreamBatchDeadlineCancelsHTTP(t *testing.T) {
	canceled := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		canceled <- struct{}{}
	}))
	defer server.Close()
	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 1, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "provider", HasJoinedURL: server.URL, Timeout: 3000},
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := svc.(*upstreamService)
	req := &UpstreamRequest{Operation: OpHasJoined, AggStrategy: RaceToSuccess, Deadline: time.Now().Add(250 * time.Millisecond)}
	result := impl.requestAllUpstreams(context.Background(), req, func(ctx context.Context, state *UpstreamServiceState) (*UpstreamResponse, error) {
		return impl.doHTTPRequestWithFullURL(ctx, state, http.MethodGet, state.HasJoinedURL, nil)
	})
	if !errors.Is(result.Error, context.DeadlineExceeded) {
		t.Fatalf("batch error = %v, want deadline exceeded", result.Error)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("batch deadline did not cancel the HTTP request at the upstream")
	}
	if info := svc.GetUpstreamStatus()["provider"]; info.FailureCount != 0 || info.Status != string(StatusAvailable) {
		t.Fatalf("batch deadline changed upstream health: %+v", info)
	}
}

func TestHasJoinedAllowsOneRecoveryProbe(t *testing.T) {
	for _, trigger := range []string{"request interval", "cooldown expiry"} {
		t.Run(trigger, func(t *testing.T) {
			var calls atomic.Int32
			probeStarted := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 2:
					close(probeStarted)
					<-r.Context().Done()
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()

			retryInterval := 1
			if trigger == "cooldown expiry" {
				retryInterval = 100
			}
			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 3, RetryInterval: retryInterval, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "provider", HasJoinedURL: server.URL, Timeout: 5000},
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := svc.HasJoined(ctx, "Alice", "test-server", nil); err != ErrAllUpstreamsFailed {
				t.Fatalf("initial lookup error = %v, want upstream failure", err)
			}
			if trigger == "cooldown expiry" {
				state := svc.(*upstreamService).upstreams["provider"]
				state.mu.Lock()
				state.hasJoinedCircuit.retryAt = time.Now().Add(-time.Second)
				state.mu.Unlock()
			}

			probeCtx, cancelProbe := context.WithCancel(ctx)
			defer cancelProbe()
			probeDone := make(chan struct{})
			go func() {
				defer close(probeDone)
				_, _ = svc.HasJoined(probeCtx, "Alice", "test-server", nil)
			}()
			select {
			case <-probeStarted:
			case <-ctx.Done():
				t.Fatal("recovery probe did not reach the upstream")
			}
			if _, err := svc.HasJoined(ctx, "Alice", "test-server", nil); err != ErrAllUpstreamsFailed || calls.Load() != 2 {
				t.Errorf("lookup during recovery got %v, upstream calls = %d, want only one probe in flight", err, calls.Load())
			}

			cancelProbe()
			<-probeDone
			if profile, err := svc.HasJoined(ctx, "Alice", "test-server", nil); profile != nil || err != nil || calls.Load() != 3 {
				t.Fatalf("lookup after probe cancellation returned (%+v, %v), calls = %d, want a new probe", profile, err, calls.Load())
			}
			if info := svc.GetUpstreamStatus()["provider"]; info.FailureCount != 1 || info.Status != string(StatusAvailable) {
				t.Fatalf("upstream status after recovery = %+v, want available with one recorded failure", info)
			}
		})
	}
}

func TestHasJoinedCircuitDoesNotAffectPublicKeys(t *testing.T) {
	var joinCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hasJoined" {
			joinCalls.Add(1)
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprint(w, `{"profilePropertyKeys":[{"publicKey":"test-key"}]}`)
	}))
	defer server.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "provider", HasJoinedURL: server.URL + "/hasJoined", PublicKeysURL: server.URL + "/publickeys", Timeout: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := svc.HasJoined(ctx, "Alice", "test-server", nil); err != ErrAllUpstreamsFailed {
		t.Fatalf("initial lookup returned %v, want timeout failure", err)
	}
	keys, complete, err := svc.GetPublicKeys(ctx)
	if err != nil || !complete || keys == nil || len(keys.ProfilePropertyKeys) != 1 || keys.ProfilePropertyKeys[0].PublicKey != "test-key" {
		t.Errorf("public key lookup returned (%+v, %t, %v), want the provider's key", keys, complete, err)
	}
	if _, err := svc.HasJoined(ctx, "Alice", "test-server", nil); err != ErrAllUpstreamsFailed || joinCalls.Load() != 1 {
		t.Fatalf("public key lookup affected the hasJoined circuit, error = %v, join calls = %d", err, joinCalls.Load())
	}
}

func TestGetPublicKeysInvalidResponseDoesNotCloseCircuit(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
	}{
		{"invalid JSON", "<html>Maintenance</html>"},
		{"null response", "null"},
		{"no keys", `{"profilePropertyKeys":[],"playerCertificateKeys":[{"publicKey":" "}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch calls.Add(1) {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 2:
					_, _ = fmt.Fprint(w, tt.body)
				default:
					_, _ = fmt.Fprint(w, `{"profilePropertyKeys":[{"publicKey":" "},{"publicKey":"test-key"},{"publicKey":"test-key"}]}`)
				}
			}))
			defer server.Close()
			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 1, RetryInterval: 2, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "provider", PublicKeysURL: server.URL, Timeout: 2000},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, _, err := svc.GetPublicKeys(ctx); err != ErrAllUpstreamsFailed {
				t.Fatalf("initial request error = %v, want upstream failure", err)
			}
			if keys, complete, err := svc.GetPublicKeys(ctx); keys != nil || complete || err != ErrAllUpstreamsFailed {
				t.Errorf("invalid probe returned (%+v, %t, %v), want upstream failure", keys, complete, err)
			}
			if info := svc.GetUpstreamStatus()["provider"]; info.Status != string(StatusUnavailable) || info.SuccessCount != 0 {
				t.Errorf("status after invalid probe = %+v, want unavailable with no successes", info)
			}
			if _, _, err := svc.GetPublicKeys(ctx); err != ErrAllUpstreamsFailed || calls.Load() != 2 {
				t.Fatalf("request after invalid probe returned %v, upstream calls = %d, want the circuit to stay open", err, calls.Load())
			}
			keys, complete, err := svc.GetPublicKeys(ctx)
			if err != nil || !complete || keys == nil || len(keys.ProfilePropertyKeys) != 1 || keys.ProfilePropertyKeys[0].PublicKey != "test-key" {
				t.Fatalf("recovery probe returned (%+v, %t, %v), want one key and a complete response", keys, complete, err)
			}
			if info := svc.GetUpstreamStatus()["provider"]; info.Status != string(StatusAvailable) || info.SuccessCount != 1 {
				t.Fatalf("status after valid probe = %+v, want available after one success", info)
			}
		})
	}
}

func TestGetPublicKeysKeepsValidPartialResponse(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "maintenance page")
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"playerCertificateKeys":[{"publicKey":"certificate-key"}]}`)
	}))
	defer good.Close()
	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "bad", PublicKeysURL: bad.URL, Timeout: 2000},
		{Id: "good", PublicKeysURL: good.URL, Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	keys, complete, err := svc.GetPublicKeys(context.Background())
	if err != nil || complete || keys == nil || len(keys.PlayerCertificateKeys) != 1 || keys.PlayerCertificateKeys[0].PublicKey != "certificate-key" {
		t.Fatalf("partial key lookup returned (%+v, %t, %v), want the healthy upstream's certificate key", keys, complete, err)
	}
	statuses := svc.GetUpstreamStatus()
	if statuses["bad"].SuccessCount != 0 || statuses["good"].SuccessCount != 1 {
		t.Fatalf("unexpected upstream stats: bad=%+v, good=%+v", statuses["bad"], statuses["good"])
	}
}

// TestUpstreamHTTP4xxDoesNotTripBreaker verifies that a 404 (or any other 4xx)
// from an upstream — which is a legitimate per-request answer like "user not
// found", not an upstream health signal — does NOT mark the upstream as
// unavailable. Only 5xx and 429 (and transport errors) should trip the breaker.
func TestUpstreamHTTP4xxDoesNotTripBreaker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	cfg := &util.UpstreamConfig{
		Services:        []string{"upstream"},
		PoolSize:        10,
		RetryInterval:   100,
		RecoveryTimeout: 60000,
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "upstream",
			ProfileURL:      server.URL + "/profile/{uuid}",
			LookupByNameURL: server.URL + "/byname/{username}",
			LookupByUUIDURL: server.URL + "/byuuid/{uuid}",
			BulkLookupURL:   server.URL + "/bulk",
			HasJoinedURL:    server.URL + "/hasJoined",
			PublicKeysURL:   server.URL + "/publickeys",
			Timeout:         5000,
			Proxy:           "",
		},
	}

	svc, err := NewUpstreamService(cfg, upstreams)
	if err != nil {
		t.Fatalf("NewUpstreamService: %v", err)
	}

	ctx := context.Background()
	_, _ = svc.LookupProfile(ctx, "00000000-0000-0000-0000-000000000000", false)

	statuses := svc.GetUpstreamStatus()
	info, ok := statuses["upstream"]
	if !ok {
		t.Fatalf("expected upstream in status map, got %v", statuses)
	}

	if info.Status != string(StatusAvailable) {
		t.Errorf("upstream status = %q, want %q (HTTP 404 must NOT trip the breaker; it's a legitimate per-request answer)",
			info.Status, StatusAvailable)
	}
	if info.TotalRequests == 0 {
		t.Errorf("TotalRequests = 0, want > 0 (the request attempt should be recorded)")
	}
	if info.SuccessCount != 0 {
		t.Errorf("SuccessCount = %d, want 0 (HTTP 404 is not a success)", info.SuccessCount)
	}
}

// TestUpstreamHTTP429TripsBreaker verifies that 429 (rate-limited) IS treated
// as a health signal and does trip the breaker (along with 5xx).
func TestUpstreamHTTP429TripsBreaker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "too many", http.StatusTooManyRequests)
	}))
	defer server.Close()

	cfg := &util.UpstreamConfig{
		Services:        []string{"upstream"},
		PoolSize:        10,
		RetryInterval:   100,
		RecoveryTimeout: 60000,
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "upstream",
			ProfileURL:      server.URL + "/profile/{uuid}",
			LookupByNameURL: server.URL + "/byname/{username}",
			LookupByUUIDURL: server.URL + "/byuuid/{uuid}",
			BulkLookupURL:   server.URL + "/bulk",
			HasJoinedURL:    server.URL + "/hasJoined",
			PublicKeysURL:   server.URL + "/publickeys",
			Timeout:         5000,
			Proxy:           "",
		},
	}

	svc, err := NewUpstreamService(cfg, upstreams)
	if err != nil {
		t.Fatalf("NewUpstreamService: %v", err)
	}

	_, _ = svc.LookupProfile(context.Background(), "00000000-0000-0000-0000-000000000000", false)

	info := svc.GetUpstreamStatus()["upstream"]
	if info.Status != string(StatusUnavailable) {
		t.Errorf("upstream status = %q, want %q (HTTP 429 should trip the breaker)",
			info.Status, StatusUnavailable)
	}
}

// TestHasJoined_EscapesQueryParams verifies that HasJoined properly URL-escapes
// the username, serverId and ip query parameters so that crafted profile names
// (containing '&', '=', etc.) cannot inject or override query parameters on the
// upstream request. Previously the URL was assembled via fmt.Sprintf without
// escaping, allowing an attacker who controlled the username to inject arbitrary
// query parameters (e.g. overriding serverId).
func TestHasJoined_EscapesQueryParams(t *testing.T) {
	type captured struct {
		username string
		serverId string
		ip       string
		raw      string
	}
	gotCh := make(chan captured, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		select {
		case gotCh <- captured{
			username: q.Get("username"),
			serverId: q.Get("serverId"),
			ip:       q.Get("ip"),
			raw:      r.URL.RawQuery,
		}:
		default:
		}
		// Minimal valid JoinedResponse JSON so HasJoined parses successfully.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"00000000000000000000000000000000","name":"foo","properties":[]}`))
	}))
	defer server.Close()

	cfg := &util.UpstreamConfig{
		Services:        []string{"a"},
		PoolSize:        10,
		RetryInterval:   100,
		RecoveryTimeout: 60000,
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "a",
			ProfileURL:      server.URL + "/profile/{uuid}",
			LookupByNameURL: server.URL + "/byname/{username}",
			LookupByUUIDURL: server.URL + "/byuuid/{uuid}",
			BulkLookupURL:   server.URL + "/bulk",
			HasJoinedURL:    server.URL + "/hasJoined",
			PublicKeysURL:   server.URL + "/publickeys",
			Timeout:         5000,
			Proxy:           "",
		},
	}

	svc, err := NewUpstreamService(cfg, upstreams)
	if err != nil {
		t.Fatalf("NewUpstreamService: %v", err)
	}

	// Username crafted to inject an extra serverId param if values are not escaped.
	maliciousUsername := "foo&serverId=evil"
	realServerId := "real-server"
	ip := "1.2.3.4"

	ctx := context.Background()
	if _, err := svc.HasJoined(ctx, maliciousUsername, realServerId, &ip); err != nil {
		t.Fatalf("HasJoined: %v", err)
	}

	var got captured
	select {
	case got = <-gotCh:
	default:
		t.Fatal("upstream was not hit")
	}

	if got.username != maliciousUsername {
		t.Errorf("upstream got username = %q, want %q (raw query: %s)",
			got.username, maliciousUsername, got.raw)
	}
	if got.serverId != realServerId {
		t.Errorf("upstream got serverId = %q, want %q (raw query: %s) — likely parameter injection via unescaped username",
			got.serverId, realServerId, got.raw)
	}
	if got.ip != ip {
		t.Errorf("upstream got ip = %q, want %q (raw query: %s)",
			got.ip, ip, got.raw)
	}
}

func TestSingleProfileIgnoresInvalidSuccessResponses(t *testing.T) {
	const profileID = "1234567890abcdef1234567890abcdef"
	lookups := []struct {
		name string
		run  func(context.Context, IUpstreamService) (*dto.CompleteProfileResponse, error)
	}{
		{"joined", func(ctx context.Context, svc IUpstreamService) (*dto.CompleteProfileResponse, error) {
			return svc.HasJoined(ctx, "Alice", "test-server", nil)
		}},
		{"profile", func(ctx context.Context, svc IUpstreamService) (*dto.CompleteProfileResponse, error) {
			return svc.LookupProfile(ctx, profileID, true)
		}},
		{"name", func(ctx context.Context, svc IUpstreamService) (*dto.CompleteProfileResponse, error) {
			return svc.LookupByName(ctx, "Alice")
		}},
		{"UUID", func(ctx context.Context, svc IUpstreamService) (*dto.CompleteProfileResponse, error) {
			return svc.LookupByUUID(ctx, profileID)
		}},
	}
	for _, lookup := range lookups {
		t.Run(lookup.name, func(t *testing.T) {
			testInvalidProfileResponses(t, profileID, lookup.run)
		})
	}
}

func testInvalidProfileResponses(t *testing.T, profileID string, lookup func(context.Context, IUpstreamService) (*dto.CompleteProfileResponse, error)) {
	t.Helper()
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed JSON", body: "<html>Maintenance</html>"},
		{name: "missing ID", body: `{"name":"Alice"}`},
		{name: "missing name", body: `{"id":"` + profileID + `"}`},
		{name: "null profile", body: "null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer bad.Close()
			sendProfile := make(chan struct{})
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-sendProfile:
					_, _ = w.Write([]byte(`{"id":"` + profileID + `","name":"Alice"}`))
				case <-r.Context().Done():
				}
			}))
			defer good.Close()

			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
				{Id: "bad", HasJoinedURL: bad.URL, ProfileURL: bad.URL, LookupByNameURL: bad.URL, LookupByUUIDURL: bad.URL, Timeout: 5000},
				{Id: "good", HasJoinedURL: good.URL, ProfileURL: good.URL, LookupByNameURL: good.URL, LookupByUUIDURL: good.URL, Timeout: 5000},
			})
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				profile, err := lookup(ctx, svc)
				if err == nil && (profile == nil || profile.ID != profileID || profile.Name != "Alice") {
					err = fmt.Errorf("unexpected profile: %+v", profile)
				}
				result <- err
			}()

			// Hold the valid response until the other response has been classified.
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				if status := svc.GetUpstreamStatus()["bad"]; status.TotalRequests > 0 {
					if status.SuccessCount != 0 {
						t.Fatal("invalid profile was counted as a successful response")
					}
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal("invalid response was not processed")
				}
			}
			close(sendProfile)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLookupBulkProfilesSkipsEmptyEntries(t *testing.T) {
	const profileID = "1234567890abcdef1234567890abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `[null, {}, {"id":"`+profileID+`"}, {"name":"Alice"}, {"id":"`+profileID+`","name":"Alice"}, {"id":"`+profileID+`","name":"Duplicate"}]`)
	}))
	defer server.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 1, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "provider", BulkLookupURL: server.URL, Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := svc.LookupBulkProfiles(context.Background(), []string{"Alice"})
	if err != nil || len(profiles) != 1 || profiles[0].Id != profileID || profiles[0].Name != "Alice" {
		t.Fatalf("bulk lookup returned (%+v, %v), want the first valid profile", profiles, err)
	}
}

func TestLookupBulkProfilesValidatesResponsesBeforeCountingSuccess(t *testing.T) {
	const profileID = "1234567890abcdef1234567890abcdef"
	type response struct {
		body  string
		valid bool
	}
	malformed := response{body: "<html>Maintenance</html>"}
	empty := response{body: "[]", valid: true}
	matched := response{body: `[{"id":"` + profileID + `","name":"Alice"}]`, valid: true}
	tests := []struct {
		name      string
		responses []response
		wantError bool
		wantMatch bool
	}{
		{name: "all malformed", responses: []response{malformed, malformed}, wantError: true},
		{name: "null instead of array", responses: []response{{body: "null"}}, wantError: true},
		{name: "object instead of array", responses: []response{{body: "{}"}}, wantError: true},
		{name: "empty array", responses: []response{empty}},
		{name: "some valid", responses: []response{malformed, matched}, wantMatch: true},
		{name: "empty array with malformed response", responses: []response{malformed, empty}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var upstreams []*util.UpstreamServiceConfig
			for i, resp := range tt.responses {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, resp.body)
				}))
				t.Cleanup(server.Close)
				upstreams = append(upstreams, &util.UpstreamServiceConfig{
					Id: fmt.Sprintf("provider-%d", i), BulkLookupURL: server.URL, Timeout: 2000,
				})
			}
			svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, upstreams)
			if err != nil {
				t.Fatal(err)
			}
			profiles, err := svc.LookupBulkProfiles(context.Background(), []string{"Alice"})
			switch {
			case tt.wantError:
				if err != ErrAllUpstreamsFailed || profiles != nil {
					t.Errorf("bulk lookup returned (%+v, %v), want all upstreams failed", profiles, err)
				}
			case tt.wantMatch:
				if err != nil || len(profiles) != 1 || profiles[0].Id != profileID || profiles[0].Name != "Alice" {
					t.Errorf("bulk lookup returned (%+v, %v), want Alice", profiles, err)
				}
			default:
				if err != nil || profiles == nil || len(profiles) != 0 {
					t.Errorf("bulk lookup returned (%+v, %v), want a non-nil empty result", profiles, err)
				}
			}

			statuses := svc.GetUpstreamStatus()
			for i, resp := range tt.responses {
				info := statuses[upstreams[i].Id]
				wantSuccesses := int64(0)
				if resp.valid {
					wantSuccesses = 1
				}
				if info.TotalRequests != 1 || info.SuccessCount != wantSuccesses {
					t.Errorf("unexpected upstream statistics for %q: %+v", resp.body, info)
				}
			}
		})
	}
}

// TestNewUpstreamService_NonPositiveConfigFallback verifies that NewUpstreamService
// normalizes non-positive RetryInterval / PoolSize / RecoveryTimeout values to safe
// defaults. Previously a misconfigured `retry_interval = 0` (e.g. via INI override)
// would crash request admission with an integer divide-by-zero panic
// the first time an upstream was marked unavailable and re-evaluated; and a
// `pool_size = 0` would cause semaphore.NewWeighted(0) to block all Acquire calls
// forever, hanging every lookup.
func TestNewUpstreamService_NonPositiveConfigFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	cfg := &util.UpstreamConfig{
		Services:        []string{"bad"},
		PoolSize:        0, // intentionally invalid
		RetryInterval:   0, // intentionally invalid — would cause divide-by-zero panic
		RecoveryTimeout: 0, // intentionally invalid
	}
	upstreams := []*util.UpstreamServiceConfig{
		{
			Id:              "bad",
			ProfileURL:      server.URL + "/profile/{uuid}",
			LookupByNameURL: server.URL + "/byname/{username}",
			LookupByUUIDURL: server.URL + "/byuuid/{uuid}",
			BulkLookupURL:   server.URL + "/bulk",
			HasJoinedURL:    server.URL + "/hasJoined",
			PublicKeysURL:   server.URL + "/publickeys",
			Timeout:         5000,
			Proxy:           "",
		},
	}

	svc, err := NewUpstreamService(cfg, upstreams)
	if err != nil {
		t.Fatalf("NewUpstreamService: %v", err)
	}

	impl, ok := svc.(*upstreamService)
	if !ok {
		t.Fatalf("svc is not *upstreamService, got %T", svc)
	}

	// After normalization the config fields must be strictly positive so that
	// downstream arithmetic (modulo) and semaphore sizing are safe.
	if impl.config.RetryInterval <= 0 {
		t.Errorf("config.RetryInterval = %d, want > 0 (must be normalized to a safe default)",
			impl.config.RetryInterval)
	}
	if impl.config.PoolSize <= 0 {
		t.Errorf("config.PoolSize = %d, want > 0 (must be normalized to a safe default)",
			impl.config.PoolSize)
	}
	if impl.config.RecoveryTimeout <= 0 {
		t.Errorf("config.RecoveryTimeout = %d, want > 0 (must be normalized to a safe default)",
			impl.config.RecoveryTimeout)
	}

	// Drive the upstream into the Unavailable state by issuing one lookup
	// (the test server returns 500, which trips the circuit breaker). Use a
	// short-deadline context so that, if PoolSize were left at 0, the
	// semaphore-blocked Acquire would unblock via ctx.Done() instead of
	// deadlocking the whole test.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const profileID = "00000000-0000-0000-0000-000000000000"
	_, _ = svc.LookupProfile(ctx, profileID, false)
	if status := svc.GetUpstreamStatus()["bad"]; status.Status != string(StatusUnavailable) {
		t.Fatalf("upstream status = %q, want unavailable before retry check", status.Status)
	}

	// The second attempt checks the retry interval while the circuit is open.
	if _, err := svc.LookupProfile(ctx, profileID, false); err != ErrAllUpstreamsFailed {
		t.Fatalf("lookup with open circuit returned %v, want no available upstream", err)
	}
}

// TestRedactProxyForLog verifies userinfo is stripped from proxy URLs in log output.
func TestRedactProxyForLog(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty is direct", "", "direct"},
		{"no userinfo passes through", "socks5://proxy.example.com:1080", "socks5://proxy.example.com:1080"},
		{"userinfo stripped from socks5", "socks5://user:secret@proxy.example.com:1080", "socks5://proxy.example.com:1080"},
		{"userinfo stripped from http", "http://admin:pw@proxy.corp:8080", "http://proxy.corp:8080"},
		{"username only stripped", "http://user@proxy:8080", "http://proxy:8080"},
		{"invalid url returns sentinel", "://not-a-url", "<invalid>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactProxyForLog(tt.input)
			if got != tt.want {
				t.Errorf("redactProxyForLog(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestLookupProfileTimeoutTripsBreaker(t *testing.T) {
	var hits atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-r.Context().Done()
	}))
	defer slow.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "slow", ProfileURL: slow.URL + "/profile/{uuid}", Timeout: 150},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.LookupProfile(context.Background(), "1234567890abcdef1234567890abcdef", false); err != ErrAllUpstreamsFailed {
		t.Fatalf("first LookupProfile err = %v, want ErrAllUpstreamsFailed", err)
	}
	if info := svc.GetUpstreamStatus()["slow"]; info.Status != string(StatusUnavailable) || info.FailureCount != 1 {
		t.Fatalf("slow status = %+v, want unavailable after timeout", info)
	}
	if _, err := svc.LookupProfile(context.Background(), "1234567890abcdef1234567890abcdef", false); err != ErrAllUpstreamsFailed {
		t.Fatalf("second LookupProfile err = %v, want ErrAllUpstreamsFailed", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("slow upstream hit %d times, want 1 (breaker should stay open)", hits.Load())
	}
}

func TestLookupByName404RecoversCircuitAndReturnsMiss(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = fmt.Fprint(w, `{"id":"1234567890abcdef1234567890abcdef","name":"Alice"}`)
		}
	}))
	defer server.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 2, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "mojang", LookupByNameURL: server.URL + "/name/{username}", Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := svc.LookupByName(ctx, "Missing"); err != ErrAllUpstreamsFailed {
		t.Fatalf("initial call err = %v, want ErrAllUpstreamsFailed", err)
	}
	if profile, err := svc.LookupByName(ctx, "Missing"); profile != nil || err != nil {
		t.Fatalf("404 probe returned (%+v, %v), want (nil, nil)", profile, err)
	}
	if info := svc.GetUpstreamStatus()["mojang"]; info.Status != string(StatusAvailable) || info.SuccessCount != 0 {
		t.Fatalf("status after 404 = %+v, want available with 0 successes", info)
	}
	if profile, err := svc.LookupByName(ctx, "Alice"); err != nil || profile == nil || profile.Name != "Alice" {
		t.Fatalf("subsequent call returned (%+v, %v), want Alice", profile, err)
	}
}

func TestPostCooldownInvalidProbeReappliesCooldown(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprint(w, "<html>still broken</html>")
		}
	}))
	defer server.Close()

	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "provider", PublicKeysURL: server.URL, Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	_, _, _ = svc.GetPublicKeys(ctx)
	state := svc.(*upstreamService).upstreams["provider"]
	state.mu.Lock()
	state.sharedCircuit.retryAt = time.Now().Add(-time.Second)
	state.mu.Unlock()

	// Cooldown expired: probe runs, gets invalid JSON, and must push retryAt forward.
	if _, _, err := svc.GetPublicKeys(ctx); err != ErrAllUpstreamsFailed {
		t.Fatalf("probe err = %v, want ErrAllUpstreamsFailed", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls after cooldown probe, got %d", calls.Load())
	}
	// Immediate next call must NOT hit the upstream again.
	if _, _, err := svc.GetPublicKeys(ctx); err != ErrAllUpstreamsFailed {
		t.Fatalf("post-probe call err = %v, want ErrAllUpstreamsFailed", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected breaker to stay in cooldown (2 calls), got %d", calls.Load())
	}
}

func TestRequestDeadlineExceedsConfiguredUpstreamTimeout(t *testing.T) {
	svc, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "custom", ProfileURL: "https://example.test/{uuid}", Timeout: 30000},
	})
	if err != nil {
		t.Fatal(err)
	}
	impl := svc.(*upstreamService)
	if impl.upstreams["custom"].client.Timeout != 0 {
		t.Fatalf("expected per-upstream http.Client.Timeout == 0, got %v", impl.upstreams["custom"].client.Timeout)
	}
	if remaining := time.Until(impl.requestDeadline()); remaining < 34*time.Second {
		t.Fatalf("requestDeadline remaining = %v, want >= 34s so 30s upstream timeout expires first", remaining)
	}
}
