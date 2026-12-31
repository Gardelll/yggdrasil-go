package service

import (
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

func TestProfileKeyRequiresActiveLocalSession(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	previousKey := util.PrivateKey
	util.PrivateKey = key
	t.Cleanup(func() { util.PrivateKey = previousKey })

	sessions := cache.NewMemoryIndexedCache[*model.Token](16)
	tokens := NewTokenService(sessions)
	profile := model.Profile{Id: uuid.New(), Name: "Alice"}
	active, err := tokens.AcquireToken(nil, nil, &profile)
	if err != nil {
		t.Fatal(err)
	}
	expired := model.NewToken("expired-session", nil, &profile)
	expired.CreatedAt = time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	if err := sessions.Set(expired.AccessToken, &expired, time.Minute); err != nil {
		t.Fatal(err)
	}
	keys := cache.NewMemoryCache[*ProfileKeyPair](16)
	if err := keys.Set(util.UnsignedString(profile.Id), &ProfileKeyPair{PrivateKey: "legacy-key"}, 0); err != nil {
		t.Fatal(err)
	}
	u := &userServiceImpl{tokenService: tokens, profileKeyCache: keys, keyPairCh: make(chan ProfileKeyPair, 1)}
	u.keyPairCh <- ProfileKeyPair{PrivateKey: "new-test-key", PublicKey: "test-public-key"}
	assertRejected := func(token string) {
		t.Helper()
		response, err := u.ProfileKey(token)
		var apiErr util.YggdrasilError
		if response != nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			t.Fatalf("certificate request returned %v, want unauthorized with no key", err)
		}
	}
	assertRejected("unknown-session")
	assertRejected(expired.AccessToken)

	for range 2 {
		response, err := u.ProfileKey(active.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if response.KeyPair.PrivateKey != "new-test-key" || response.PublicKeySignature == "" {
			t.Fatal("active player did not receive the new signed keypair")
		}
	}
	if _, err := tokens.RemoveAccessToken(active.AccessToken); err != nil {
		t.Fatal(err)
	}
	assertRejected(active.AccessToken)
}
