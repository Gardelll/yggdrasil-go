package service

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"yggdrasil-go/cache"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/util"
)

func newJoinTestServices(t *testing.T, sessions cache.Cache[*model.AuthenticationSession]) (SessionService, TokenService, *model.Token) {
	t.Helper()
	tokens := NewTokenService(cache.NewMemoryIndexedCache[*model.Token](16))
	profile := model.Profile{Id: uuid.New(), Name: "Alice"}
	token, err := tokens.AcquireToken(nil, nil, &profile)
	if err != nil {
		t.Fatal(err)
	}
	return NewSessionService(sessions, tokens, nil), tokens, token
}

func TestHasJoinedRejectsRevokedAccessToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := util.PrivateKey
	util.PrivateKey = key
	t.Cleanup(func() { util.PrivateKey = oldKey })

	svc, tokens, token := newJoinTestServices(t, cache.NewMemoryCache[*model.AuthenticationSession](16))
	ctx := context.Background()
	profile := token.SelectedProfile
	const serverID, ip = "test-server", "192.0.2.10"
	if err := svc.JoinServer(ctx, token.AccessToken, serverID, util.UnsignedString(profile.Id), ip); err != nil {
		t.Fatal(err)
	}
	if response, err := svc.HasJoinedServer(ctx, serverID, profile.Name, ip, "https://example.test"); err != nil || response == nil {
		t.Fatalf("live join was rejected: %v", err)
	}
	if err := tokens.RemoveAll(profile.Id); err != nil {
		t.Fatal(err)
	}
	response, err := svc.HasJoinedServer(ctx, serverID, profile.Name, ip, "https://example.test")
	var apiErr util.YggdrasilError
	if response != nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusNoContent {
		t.Fatalf("revoked join returned (%+v, %v), want no content", response, err)
	}
}

type failingJoinCacheWrite struct {
	cache.Cache[*model.AuthenticationSession]
}

func (failingJoinCacheWrite) Set(string, *model.AuthenticationSession, time.Duration) error {
	return errors.New("synthetic join cache write failure")
}

func TestJoinServerReportsCacheWriteFailure(t *testing.T) {
	cache := failingJoinCacheWrite{cache.NewMemoryCache[*model.AuthenticationSession](16)}
	svc, _, token := newJoinTestServices(t, cache)
	err := svc.JoinServer(context.Background(), token.AccessToken, "test-server", util.UnsignedString(token.SelectedProfile.Id), "")
	var apiErr util.YggdrasilError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("JoinServer returned %v, want service unavailable", err)
	}
}

func TestJoinServerRejectsUnknownTokenWithoutUpstream(t *testing.T) {
	svc, _, token := newJoinTestServices(t, cache.NewMemoryCache[*model.AuthenticationSession](16))
	err := svc.JoinServer(context.Background(), "unknown-token", "test-server", util.UnsignedString(token.SelectedProfile.Id), "")
	var apiErr util.YggdrasilError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("JoinServer returned %v, want invalid token", err)
	}
}

func TestUpstreamsAreUsedForHasJoinedOnly(t *testing.T) {
	const username, profileID, serverID, ip = "RemotePlayer", "remote-profile", "test-server", "192.0.2.10"
	var lookups atomic.Int32
	firstLookup := make(chan struct{})
	newUpstream := func(status int) *httptest.Server {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lookups.Add(1)
			query := r.URL.Query()
			if r.Method != http.MethodGet || r.URL.Path != "/hasJoined" || len(query) != 3 ||
				query.Get("username") != username || query.Get("serverId") != serverID || query.Get("ip") != ip ||
				r.ContentLength != 0 || r.Header.Get("Authorization") != "" {
				t.Error("upstream received something other than the expected hasJoined query")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if status == http.StatusNoContent {
				w.WriteHeader(status)
				close(firstLookup)
				return
			}
			select {
			case <-firstLookup:
			case <-r.Context().Done():
				return
			}
			if err := json.NewEncoder(w).Encode(dto.JoinedResponse{ID: profileID, Name: username}); err != nil {
				t.Errorf("write upstream profile: %v", err)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}
	first, second := newUpstream(http.StatusNoContent), newUpstream(http.StatusOK)
	upstream, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "first", HasJoinedURL: first.URL + "/hasJoined", Timeout: 2000},
		{Id: "second", HasJoinedURL: second.URL + "/hasJoined", Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions := cache.NewMemoryCache[*model.AuthenticationSession](16)
	svc := NewSessionService(sessions, NewTokenService(cache.NewMemoryIndexedCache[*model.Token](16)), upstream)
	ctx := context.Background()
	err = svc.JoinServer(ctx, "unknown-token", serverID, profileID, ip)
	var apiErr util.YggdrasilError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("JoinServer returned %v, want invalid token", err)
	}
	if calls := lookups.Load(); calls != 0 {
		t.Fatalf("JoinServer made %d upstream requests", calls)
	}
	if _, ok := sessions.Get(serverID); ok {
		t.Fatal("JoinServer created a local session for an unknown token")
	}
	response, err := svc.HasJoinedServer(ctx, serverID, username, ip, "https://example.test")
	if err != nil || response == nil || response.ID != profileID || response.Name != username {
		t.Fatalf("HasJoinedServer returned (%+v, %v), want the matching upstream profile", response, err)
	}
	if calls := lookups.Load(); calls != 2 {
		t.Fatalf("HasJoinedServer made %d upstream queries, want 2", calls)
	}
}

type failingJoinCacheRemoval struct {
	cache.Cache[*model.AuthenticationSession]
}

func (failingJoinCacheRemoval) Remove(string) bool { return false }

func TestHasJoinedRejectsExpiredJoinWhenCleanupFails(t *testing.T) {
	cache := failingJoinCacheRemoval{cache.NewMemoryCache[*model.AuthenticationSession](16)}
	svc, _, token := newJoinTestServices(t, cache)
	const serverID = "test-server"
	session := model.NewAuthenticationSession(serverID, token, "")
	session.CreatedAt -= time.Minute.Milliseconds()
	if err := cache.Set(serverID, &session, time.Minute); err != nil {
		t.Fatal(err)
	}
	response, err := svc.HasJoinedServer(context.Background(), serverID, token.SelectedProfile.Name, "", "https://example.test")
	var apiErr util.YggdrasilError
	if response != nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusNoContent {
		t.Fatalf("expired join returned (%+v, %v), want no content", response, err)
	}
}

func TestHasJoinedWrapsUpstreamErrorAsServiceUnavailable(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()

	upstream, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "bad", HasJoinedURL: failing.URL, Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewSessionService(
		cache.NewMemoryCache[*model.AuthenticationSession](16),
		NewTokenService(cache.NewMemoryIndexedCache[*model.Token](16)),
		upstream,
	)
	resp, err := svc.HasJoinedServer(context.Background(), "srv-1", "Alice", "", "https://example.test")
	var apiErr util.YggdrasilError
	if resp != nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("HasJoinedServer returned (%+v, %v), want 503 YggdrasilError", resp, err)
	}
}
