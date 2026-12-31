package service

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"yggdrasil-go/cache"
	"yggdrasil-go/model"
)

type delayedSessionRead struct {
	cache.IndexedCache[*model.Token]
	read   chan struct{}
	resume chan struct{}
}

func (c delayedSessionRead) Get(key string) (*model.Token, bool) {
	token, ok := c.IndexedCache.Get(key)
	close(c.read)
	<-c.resume
	return token, ok
}

func TestUpdateProfileDoesNotRestoreRevokedSession(t *testing.T) {
	shared := cache.NewMemoryIndexedCache[*model.Token](16)
	store := NewTokenService(shared)
	profile := model.Profile{Id: uuid.New(), Name: "original"}
	token, err := store.AcquireToken(nil, nil, &profile)
	if err != nil {
		t.Fatal(err)
	}

	delayed := delayedSessionRead{shared, make(chan struct{}), make(chan struct{})}
	updater := NewTokenService(delayed)
	resume := sync.OnceFunc(func() { close(delayed.resume) })
	defer resume()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		updated := profile
		updated.Name = "updated"
		updater.UpdateProfile(profile.Id, &updated)
	}()
	select {
	case <-delayed.read:
	case <-time.After(2 * time.Second):
		t.Fatal("profile update did not read the cached token")
	}
	if err := store.RemoveAll(profile.Id); err != nil {
		t.Fatal(err)
	}
	resume()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("profile update did not finish")
	}
	if _, ok := store.GetToken(token.AccessToken); ok {
		t.Fatal("profile update recreated the revoked token")
	}
	if token.SelectedProfile.Name != profile.Name {
		t.Fatal("profile update mutated a token already handed out to a reader")
	}
}
