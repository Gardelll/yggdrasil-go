package service

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"yggdrasil-go/cache"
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

type joinUpstreamStub struct {
	IUpstreamService
	verify func(context.Context, string, string, string) error
}

func (s joinUpstreamStub) VerifySession(ctx context.Context, accessToken, profileID, serverID string) error {
	return s.verify(ctx, accessToken, profileID, serverID)
}

func TestJoinServerStillDelegatesUnknownTokenToConfiguredUpstream(t *testing.T) {
	ctx := context.Background()
	const token, profileID, serverID = "upstream-token", "upstream-profile", "test-server"
	upstreamError := errors.New("upstream rejected the join")
	called := false
	upstream := joinUpstreamStub{verify: func(gotCtx context.Context, gotToken, gotProfile, gotServer string) error {
		called = true
		if gotCtx != ctx || gotToken != token || gotProfile != profileID || gotServer != serverID {
			t.Error("join parameters changed before calling the upstream")
		}
		return upstreamError
	}}
	svc := NewSessionService(cache.NewMemoryCache[*model.AuthenticationSession](16), NewTokenService(cache.NewMemoryIndexedCache[*model.Token](16)), upstream)
	if err := svc.JoinServer(ctx, token, serverID, profileID, ""); !called || !errors.Is(err, upstreamError) {
		t.Fatalf("JoinServer returned %v, want the upstream result", err)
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
