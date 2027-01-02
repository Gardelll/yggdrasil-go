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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/util"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestRegisterWithoutSMTP tests user registration when SMTP is disabled
func TestRegisterWithoutSMTP(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create services with SMTP disabled
	smtpConfig := &SmtpConfig{
		Enabled: false,
	}
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, smtpConfig)
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	userService := NewUserService(tokenService, regTokenService, db, profileKeyCache, nil, false)

	// Test registration
	username := "test@example.com"
	password := "password123"
	profileName := "YggTestUser001"
	ip := "127.0.0.1"

	response, err := userService.Register(context.Background(), username, password, profileName, ip)
	if err != nil {
		t.Fatalf("Registration failed: %v", err)
	}

	if response == nil {
		t.Fatal("Expected response, got nil")
	}

	// Verify user was created with EmailVerified = true
	var user model.User
	err = db.Where("email = ?", username).First(&user).Error
	if err != nil {
		t.Fatalf("Failed to find user: %v", err)
	}

	if !user.EmailVerified {
		t.Error("Expected user to be verified when SMTP is disabled, but EmailVerified is false")
	}

	if user.Email != username {
		t.Errorf("Expected email %s, got %s", username, user.Email)
	}

	if user.ProfileName != profileName {
		t.Errorf("Expected profile name %s, got %s", profileName, user.ProfileName)
	}
}

// TestRegisterWithSMTP tests user registration when SMTP is enabled
func TestRegisterWithSMTP(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create services with SMTP enabled
	smtpConfig := &SmtpConfig{
		Enabled:               true,
		SmtpServer:            "localhost",
		SmtpPort:              25,
		EmailFrom:             "test@example.com",
		TitlePrefix:           "[Test]",
		RegisterTemplate:      "Test template {{.AccessToken}}",
		ResetPasswordTemplate: "Reset template {{.AccessToken}}",
	}
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, smtpConfig)
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	userService := NewUserService(tokenService, regTokenService, db, profileKeyCache, nil, false)

	// Test registration
	username := "test2@example.com"
	password := "password123"
	profileName := "YggTestUser002"
	ip := "127.0.0.1"

	response, err := userService.Register(context.Background(), username, password, profileName, ip)
	if err != nil {
		t.Fatalf("Registration failed: %v", err)
	}

	if response == nil {
		t.Fatal("Expected response, got nil")
	}

	// Verify user was created with EmailVerified = false
	var user model.User
	err = db.Where("email = ?", username).First(&user).Error
	if err != nil {
		t.Fatalf("Failed to find user: %v", err)
	}

	if user.EmailVerified {
		t.Error("Expected user to be unverified when SMTP is enabled, but EmailVerified is true")
	}
}

// TestRegisterEmailFormat tests which email formats registration accepts and rejects
func TestRegisterEmailFormat(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create services with SMTP disabled
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, &SmtpConfig{Enabled: false})
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	userService := NewUserService(tokenService, regTokenService, db, profileKeyCache, nil, false)

	accepted := []string{
		"plain_user1@example.com",
		"first.last@gmail.com",
		"name+tag@example.com",
		"a-b@example.com",
		"user@my-domain.com",
		"First.Last+tag@mail.my-domain.co.uk",
	}
	for i, email := range accepted {
		t.Run("accept "+email, func(t *testing.T) {
			_, err := userService.Register(context.Background(), email, "password123", fmt.Sprintf("AcceptedUser%d", i), "127.0.0.1")
			if err != nil {
				t.Fatalf("Expected %q to be accepted, got: %v", email, err)
			}
			var user model.User
			if err := db.Where("email = ?", email).First(&user).Error; err != nil {
				t.Fatalf("Failed to find user: %v", err)
			}
			if user.Email != email {
				t.Errorf("Expected email to be stored unchanged as %q, got %q", email, user.Email)
			}
		})
	}

	rejected := []string{
		"",
		"example.com",
		"@example.com",
		"user@",
		"user@localhost",
		"user@@example.com",
		"user@other@example.com",
		".user@example.com",
		"user.@example.com",
		"first..last@example.com",
		"user@.example.com",
		"user@example.com.",
		"user@example..com",
		"user@-example.com",
		"user@example-.com",
		"user@example.-com",
		"user@example.com-",
		" user@example.com",
		"user@example.com ",
		"first last@example.com",
		"user@exam ple.com",
		"user\t@example.com",
		"user@example.com\n",
		"user@example.com\r\nBcc: victim@example.com",
		"user\r\n@example.com",
		"user\x00@example.com",
		"user\x7f@example.com",
		"user\u0085@example.com",
		"user\u2028@example.com",
		`"user"@example.com`,
		`"first last"@example.com`,
		"Name <a@b.com>",
		"<a@b.com>",
		"a@example.com,b@example.com",
	}
	expectedErr := util.NewIllegalArgumentError("bad format(valid email, password longer than 5, profileName longer than 1)")
	for i, email := range rejected {
		t.Run(fmt.Sprintf("reject %q", email), func(t *testing.T) {
			_, err := userService.Register(context.Background(), email, "password123", fmt.Sprintf("RejectedUser%d", i), "127.0.0.1")
			if err != expectedErr {
				t.Errorf("Expected %q to be rejected with %v, got: %v", email, expectedErr, err)
			}
		})
	}
}

// TestResetPasswordWithoutSMTP tests password reset when SMTP is disabled
func TestResetPasswordWithoutSMTP(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create services with SMTP disabled
	smtpConfig := &SmtpConfig{
		Enabled: false,
	}
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, smtpConfig)
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	userService := NewUserService(tokenService, regTokenService, db, profileKeyCache, nil, false)

	// Create a test user
	user := model.User{
		ID:            uuid.New(),
		Email:         "test3@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "YggTestUser003",
	}
	err = db.Create(&user).Error
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Test reset password - should fail with clear error
	err = userService.ResetPassword(user.Email, "newpassword123", "invalid-token")
	if err == nil {
		t.Error("Expected error when resetting password without SMTP, but got nil")
	}

	// Verify error message contains expected text
	expectedMsg := "密码重置功能当前不可用"
	if err != nil && !contains(err.Error(), expectedMsg) {
		t.Errorf("Expected error message to contain '%s', got: %s", expectedMsg, err.Error())
	}
}

func TestResetPasswordKeepsTokenWhenPasswordIsInvalid(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	const email, originalHash = "reset@example.com", "original-password-hash"
	user := model.User{ID: uuid.New(), Email: email, Password: originalHash, ProfileName: "ResetUser"}
	if err := u.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	resetCache := cache.NewMemoryCache[model.RegToken](16)
	u.regTokenService = NewRegTokenService(resetCache, &SmtpConfig{Enabled: true})
	token := model.NewRegToken(email)
	token.Type = uint(ResetPasswordToken)
	if err := resetCache.Set(token.AccessToken, token, regTokenTTL); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ password, message string }{
		{"short", "bad format(password longer than 5)"},
		{strings.Repeat("é", 37), "bad format(password too long)"},
	} {
		if err := u.ResetPassword(email, tc.password, token.AccessToken); err == nil || err.Error() != tc.message {
			t.Fatalf("reset returned %v, want %q", err, tc.message)
		}
		var reloaded model.User
		if err := u.db.First(&reloaded, "id = ?", user.ID).Error; err != nil {
			t.Fatal(err)
		}
		if reloaded.Password != originalHash {
			t.Fatal("invalid password changed the account's password hash")
		}
	}
	newPassword := strings.Repeat("é", 36)
	if err := u.ResetPassword(email, newPassword, token.AccessToken); err != nil {
		t.Fatalf("retry with the same token and a 72-byte password: %v", err)
	}
	if _, err := u.Login(email, newPassword, nil, false, "192.0.2.11"); err != nil {
		t.Fatalf("login with the new password: %v", err)
	}
}

func TestResetPasswordRejectsOtherOutstandingLinks(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	user := model.User{ID: uuid.New(), Email: "reset@example.com", ProfileName: "ResetUser"}
	if err := u.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	tokens := &recordedResetTokenCache{Cache: cache.NewMemoryCache[model.RegToken](16)}
	var (
		mu       sync.Mutex
		messages []string
	)
	host, port, stop := startFakeSMTPServer(t, &messages, &mu)
	defer stop()
	u.regTokenService = NewRegTokenService(tokens, &SmtpConfig{
		Enabled:               true,
		SmtpServer:            host,
		SmtpPort:              port,
		EmailFrom:             "noreply@example.com",
		ResetPasswordTemplate: `TOKEN={{.AccessToken}}`,
	})
	newLink := func() string {
		t.Helper()
		token := model.NewRegToken(user.Email)
		token.Type = uint(ResetPasswordToken)
		if err := tokens.Set(token.AccessToken, token, regTokenTTL); err != nil {
			t.Fatal(err)
		}
		return token.AccessToken
	}
	older, newer := newLink(), newLink()
	if err := u.ResetPassword(user.Email, "new-password", newer); err != nil {
		t.Fatal(err)
	}
	if err := u.ResetPassword(user.Email, "another-password", older); err == nil || err.Error() != util.MessageInvalidToken {
		t.Fatalf("reset with the outstanding link returned %v, want invalid token", err)
	}
	if err := u.SendEmail(user.Email, ResetPasswordToken, "192.0.2.10"); err != nil {
		t.Fatalf("issue a link after reset: %v", err)
	}
	if tokens.last.PasswordResetVersion != 1 {
		t.Fatalf("new link was issued for version %d, want 1", tokens.last.PasswordResetVersion)
	}
	if err := u.ResetPassword(user.Email, "another-password", tokens.last.AccessToken); err != nil {
		t.Fatalf("reset with a newly issued link: %v", err)
	}
}

type recordedResetTokenCache struct {
	cache.Cache[model.RegToken]
	last model.RegToken
}

func (c *recordedResetTokenCache) Set(key string, token model.RegToken, ttl time.Duration) error {
	c.last = token
	return c.Cache.Set(key, token, ttl)
}

type synchronizedResetChecks struct {
	RegTokenService
	checks atomic.Int32
	ready  chan struct{}
	resume chan struct{}
}

func (s *synchronizedResetChecks) CheckToken(accessToken string, expected RegTokenType) (model.RegToken, error) {
	token, err := s.RegTokenService.CheckToken(accessToken, expected)
	if s.checks.Add(1) <= 2 {
		s.ready <- struct{}{}
		<-s.resume
	}
	return token, err
}

func TestConcurrentResetWithDistinctLinksOnlySucceedsOnce(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	db, err := u.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	user := model.User{ID: uuid.New(), Email: "reset@example.com", ProfileName: "ResetUser"}
	if err := u.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	cache := cache.NewMemoryCache[model.RegToken](16)
	checks := &synchronizedResetChecks{
		RegTokenService: NewRegTokenService(cache, &SmtpConfig{Enabled: true}),
		ready:           make(chan struct{}, 2), resume: make(chan struct{}),
	}
	u.regTokenService = checks
	release := sync.OnceFunc(func() { close(checks.resume) })
	defer release()
	results := make(chan error, 2)
	for range 2 {
		token := model.NewRegToken(user.Email)
		token.Type = uint(ResetPasswordToken)
		if err := cache.Set(token.AccessToken, token, regTokenTTL); err != nil {
			t.Fatal(err)
		}
		go func() { results <- u.ResetPassword(user.Email, "new-password", token.AccessToken) }()
	}
	deadline := time.After(5 * time.Second)
	for range 2 {
		select {
		case <-checks.ready:
		case <-deadline:
			t.Fatal("both resets did not reach token validation")
		}
	}
	release()
	successes := 0
	for range 2 {
		select {
		case err := <-results:
			if err == nil {
				successes++
			} else if err.Error() != util.MessageInvalidToken {
				t.Fatalf("losing reset returned %v, want invalid token", err)
			}
		case <-deadline:
			t.Fatal("reset did not finish")
		}
	}
	if successes != 1 {
		t.Fatalf("%d password resets succeeded, want 1", successes)
	}
}

// newLoginTestService builds an isolated user service for login rate-limit tests.
func newLoginTestService(t *testing.T) UserService {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}); err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}
	smtpConfig := &SmtpConfig{Enabled: false}
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, smtpConfig)
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	return NewUserService(tokenService, regTokenService, db, profileKeyCache, nil, false)
}

type failingSessionRevocationCache struct {
	cache.IndexedCache[*model.Token]
}

func (failingSessionRevocationCache) RemoveByIndex(string) ([]string, error) {
	return nil, errors.New("synthetic session deletion failure")
}

func TestSignoutReportsSessionRevocationFailure(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	const email, password, ip = "alice@example.com", "password", "192.0.2.10"
	if _, err := u.Register(context.Background(), email, password, "Alice", ip); err != nil {
		t.Fatal(err)
	}
	u.tokenService = NewTokenService(failingSessionRevocationCache{cache.NewMemoryIndexedCache[*model.Token](16)})
	var yggErr util.YggdrasilError
	if err := u.Signout(email, password, ip); !errors.As(err, &yggErr) || yggErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("Signout returned %v, want service unavailable", err)
	}
}

type failingSingleSessionRevocationCache struct {
	cache.IndexedCache[*model.Token]
	key string
}

func (c failingSingleSessionRevocationCache) RemoveWithError(key string) (bool, error) {
	if key == c.key {
		return false, errors.New("synthetic session deletion failure")
	}
	return c.IndexedCache.RemoveWithError(key)
}

func TestSessionDeletionFailureIsReported(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	const email, password, ip = "alice@example.com", "password", "192.0.2.10"
	if _, err := u.Register(context.Background(), email, password, "Alice", ip); err != nil {
		t.Fatal(err)
	}
	old, err := u.Login(email, password, nil, false, ip)
	if err != nil {
		t.Fatal(err)
	}
	store := u.tokenService
	cache := store.(*tokenStore).tokenCache
	oldToken, ok := store.GetToken(old.AccessToken)
	if !ok {
		t.Fatal("login did not create a session")
	}
	u.tokenService = NewTokenService(failingSingleSessionRevocationCache{cache, old.AccessToken})
	assertUnavailable := func(err error) {
		t.Helper()
		var yggErr util.YggdrasilError
		if !errors.As(err, &yggErr) || yggErr.Status != http.StatusServiceUnavailable {
			t.Fatalf("got %v, want service unavailable", err)
		}
	}
	assertUnavailable(u.Invalidate(old.AccessToken))
	refreshed, err := u.Refresh(old.AccessToken, &old.ClientToken, false, nil)
	if refreshed != nil {
		t.Fatal("refresh returned a replacement session after deletion failed")
	}
	assertUnavailable(err)
	if members := cache.GetByIndex(util.UnsignedString(oldToken.SelectedProfile.Id)); len(members) != 1 || members[0] != old.AccessToken {
		t.Fatal("a failed refresh did not discard its unused session")
	}
	if err := u.Validate(old.AccessToken, &old.ClientToken); err != nil {
		t.Fatalf("failed invalidation revoked the original session: %v", err)
	}

	u.tokenService = store
	for range 2 {
		if err := u.Invalidate(old.AccessToken); err != nil {
			t.Fatalf("retry invalidation: %v", err)
		}
	}
	if err := u.Validate(old.AccessToken, &old.ClientToken); err == nil {
		t.Fatal("successful invalidation left the session active")
	}
}

type synchronizedSessionReads struct {
	TokenService
	checks  atomic.Int32
	started chan struct{}
	resume  chan struct{}
}

func (s *synchronizedSessionReads) VerifyToken(accessToken string, clientToken *string) model.AvailableLevel {
	level := s.TokenService.VerifyToken(accessToken, clientToken)
	if s.checks.Add(1) <= 2 {
		s.started <- struct{}{}
		<-s.resume
	}
	return level
}

func TestConcurrentRefreshProducesOneUsableSession(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	db, err := u.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // Both requests must see the same in-memory SQLite database.
	const email, password, ip = "alice@example.com", "password", "192.0.2.10"
	if _, err := u.Register(context.Background(), email, password, "Alice", ip); err != nil {
		t.Fatal(err)
	}
	old, err := u.Login(email, password, nil, false, ip)
	if err != nil {
		t.Fatal(err)
	}
	shared := &synchronizedSessionReads{
		TokenService: u.tokenService, started: make(chan struct{}, 2), resume: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(shared.resume) })
	defer release()
	type result struct {
		response *LoginResponse
		err      error
	}
	results := make(chan result, 2)
	for range 2 {
		instance := &userServiceImpl{db: u.db, tokenService: shared}
		go func() {
			response, err := instance.Refresh(old.AccessToken, &old.ClientToken, false, nil)
			results <- result{response, err}
		}()
	}
	deadline := time.After(2 * time.Second)
	for range 2 {
		select {
		case <-shared.started:
		case <-deadline:
			t.Fatal("both refreshes did not validate the original session")
		}
	}
	release()
	var winner *LoginResponse
	for range 2 {
		select {
		case result := <-results:
			if result.err == nil {
				if winner != nil || result.response == nil {
					t.Fatal("expected exactly one refresh response")
				}
				winner = result.response
			} else if result.response != nil || result.err.Error() != util.MessageInvalidToken {
				t.Fatalf("losing refresh returned %v", result.err)
			}
		case <-deadline:
			t.Fatal("refresh did not finish")
		}
	}
	if winner == nil {
		t.Fatal("both refreshes failed")
	}
	if err := u.Validate(winner.AccessToken, &winner.ClientToken); err != nil {
		t.Fatalf("winning session is invalid: %v", err)
	}
	if members := u.tokenService.(*tokenStore).tokenCache.GetByIndex(winner.SelectedProfile.Id); len(members) != 1 || members[0] != winner.AccessToken {
		t.Fatal("a concurrent refresh left an extra session")
	}
}

type pausedRevocationCache struct {
	cache.IndexedCache[*model.Token]
	snapshotTaken chan struct{}
	resume        chan struct{}
	sessionIssued chan struct{}
}

func (c pausedRevocationCache) SetWithIndex(key string, value *model.Token, ttl time.Duration, indexKey string) error {
	c.sessionIssued <- struct{}{}
	return c.IndexedCache.SetWithIndex(key, value, ttl, indexKey)
}

func (c pausedRevocationCache) RemoveByIndex(indexKey string) ([]string, error) {
	// Model Redis, which deletes the entries in its SMEMBERS snapshot.
	members := c.GetByIndex(indexKey)
	close(c.snapshotTaken)
	<-c.resume
	for _, key := range members {
		if _, err := c.RemoveWithError(key); err != nil {
			return nil, err
		}
	}
	return members, nil
}

func TestPasswordResetPreventsConcurrentSessionRefresh(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "account.sqlite") + "?_journal_mode=WAL&_busy_timeout=5000"
	openDB := func() *gorm.DB {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return db
	}
	resetDB, refreshDB := openDB(), openDB()
	if err := resetDB.AutoMigrate(&model.User{}); err != nil {
		t.Fatal(err)
	}
	const email = "alice@example.com"
	account := model.User{ID: uuid.New(), Email: email, ProfileName: "Alice"}
	if err := resetDB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	sessions := cache.NewMemoryIndexedCache[*model.Token](16)
	old, err := NewTokenService(sessions).AcquireToken(&account, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	shared := pausedRevocationCache{
		sessions, make(chan struct{}), make(chan struct{}), make(chan struct{}, 1),
	}
	resume := sync.OnceFunc(func() { close(shared.resume) })
	defer resume()
	resetCache := cache.NewMemoryCache[model.RegToken](16)
	token := model.NewRegToken(email)
	token.Type = uint(ResetPasswordToken)
	if err := resetCache.Set(token.AccessToken, token, regTokenTTL); err != nil {
		t.Fatal(err)
	}
	resetter := &userServiceImpl{
		db: resetDB, tokenService: NewTokenService(shared),
		regTokenService: NewRegTokenService(resetCache, &SmtpConfig{Enabled: true}),
	}
	refresher := &userServiceImpl{db: refreshDB, tokenService: NewTokenService(shared)}
	lockAttempted := make(chan struct{})
	if err := refreshDB.Callback().Update().Before("gorm:update").Register("test:session_lock", func(*gorm.DB) {
		close(lockAttempted)
	}); err != nil {
		t.Fatal(err)
	}
	resetResult := make(chan error, 1)
	go func() { resetResult <- resetter.ResetPassword(email, "new-password", token.AccessToken) }()
	deadline := time.After(5 * time.Second)
	select {
	case <-shared.snapshotTaken:
	case err := <-resetResult:
		t.Fatalf("reset exited before revocation: %v", err)
	case <-deadline:
		t.Fatal("reset did not reach revocation")
	}

	refreshResult := make(chan error, 1)
	go func() {
		_, err := refresher.Refresh(old.AccessToken, &old.ClientToken, false, nil)
		refreshResult <- err
	}()
	select {
	case <-lockAttempted:
	case <-shared.sessionIssued:
		t.Fatal("refresh issued a session while password reset was revoking its snapshot")
	case err := <-refreshResult:
		t.Fatalf("refresh exited before attempting the account lock: %v", err)
	case <-deadline:
		t.Fatal("refresh did not attempt to lock the account")
	}
	resume()
	select {
	case err := <-resetResult:
		if err != nil {
			t.Fatalf("reset: %v", err)
		}
	case <-deadline:
		t.Fatal("password reset did not finish")
	}
	select {
	case err := <-refreshResult:
		if err == nil || err.Error() != util.MessageInvalidToken {
			t.Fatalf("refresh after reset returned %v, want invalid token", err)
		}
	case <-deadline:
		t.Fatal("refresh did not finish")
	}
	if members := sessions.GetByIndex(util.UnsignedString(account.ID)); len(members) != 0 {
		t.Fatal("password reset left a session in the index")
	}
}

func TestResetPasswordRevokesSessionsAndRetriesAfterCacheFailure(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	const email, password, ip = "alice@example.com", "password", "192.0.2.10"
	if _, err := u.Register(context.Background(), email, password, "Alice", ip); err != nil {
		t.Fatal(err)
	}
	var sessions []*LoginResponse
	for range 2 {
		session, err := u.Login(email, password, nil, false, ip)
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
	}
	var original model.User
	if err := u.db.First(&original, "email = ?", email).Error; err != nil {
		t.Fatal(err)
	}
	resetCache := cache.NewMemoryCache[model.RegToken](16)
	token := model.NewRegToken(email)
	token.Type = uint(ResetPasswordToken)
	if err := resetCache.Set(token.AccessToken, token, regTokenTTL); err != nil {
		t.Fatal(err)
	}
	u.regTokenService = NewRegTokenService(resetCache, &SmtpConfig{Enabled: true})
	store := u.tokenService
	u.tokenService = NewTokenService(failingSessionRevocationCache{store.(*tokenStore).tokenCache})
	const newPassword = "updated-password"
	var yggErr util.YggdrasilError
	if err := u.ResetPassword(email, newPassword, token.AccessToken); !errors.As(err, &yggErr) || yggErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("reset returned %v, want service unavailable", err)
	}
	var afterFailure model.User
	if err := u.db.First(&afterFailure, "id = ?", original.ID).Error; err != nil {
		t.Fatal(err)
	}
	if afterFailure.Password != original.Password {
		t.Fatal("failed session revocation committed the new password")
	}

	u.tokenService = store
	if err := u.ResetPassword(email, newPassword, token.AccessToken); err != nil {
		t.Fatalf("retry with the same reset token failed: %v", err)
	}
	for _, session := range sessions {
		if err := u.Validate(session.AccessToken, &session.ClientToken); err == nil {
			t.Error("a session created before password reset is still valid")
		}
	}
	if _, err := u.Login(email, newPassword, nil, false, ip); err != nil {
		t.Fatalf("login with the reset password failed: %v", err)
	}
	if _, ok := resetCache.Get(token.AccessToken); ok {
		t.Error("successful reset did not consume the link")
	}
}

type partiallyFailingSessionCache struct {
	cache.IndexedCache[*model.Token]
	attemptedKey string
}

func (c *partiallyFailingSessionCache) SetWithIndex(key string, value *model.Token, ttl time.Duration, indexKey string) error {
	c.attemptedKey = key
	if err := c.IndexedCache.SetWithIndex(key, value, ttl, indexKey); err != nil {
		return err
	}
	return errors.New("synthetic error after writing a session")
}

func TestSessionWriteFailurePreservesExistingSession(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	const email, password, ip = "alice@example.com", "password", "192.0.2.10"
	if _, err := u.Register(context.Background(), email, password, "Alice", ip); err != nil {
		t.Fatal(err)
	}
	store := u.tokenService
	old, err := u.Login(email, password, nil, false, ip)
	if err != nil {
		t.Fatal(err)
	}
	broken := &partiallyFailingSessionCache{IndexedCache: store.(*tokenStore).tokenCache}
	u.tokenService = NewTokenService(broken)

	assertFailedIssuance := func(response *LoginResponse, err error) {
		t.Helper()
		var yggErr util.YggdrasilError
		if response != nil || !errors.As(err, &yggErr) || yggErr.Status != http.StatusServiceUnavailable {
			t.Fatalf("issue token returned (%+v, %v), want service unavailable with no session", response, err)
		}
		if _, ok := broken.Get(broken.attemptedKey); ok {
			t.Error("failed issuance left a partially written session in the cache")
		}
	}
	assertFailedIssuance(u.Login(email, password, nil, false, ip))
	assertFailedIssuance(u.Refresh(old.AccessToken, &old.ClientToken, false, nil))
	if err := u.Validate(old.AccessToken, &old.ClientToken); err != nil {
		t.Fatalf("failed refresh revoked the previous session: %v", err)
	}

	u.tokenService = store
	refreshed, err := u.Refresh(old.AccessToken, &old.ClientToken, false, nil)
	if err != nil {
		t.Fatalf("refresh retry failed: %v", err)
	}
	if err := u.Validate(refreshed.AccessToken, &refreshed.ClientToken); err != nil {
		t.Fatalf("replacement session is invalid: %v", err)
	}
	if err := u.Validate(old.AccessToken, &old.ClientToken); err == nil {
		t.Fatal("successful refresh did not revoke the previous session")
	}
}

// isTooManyRequests returns true if err is a 429 YggdrasilError.
func isTooManyRequests(err error) bool {
	if err == nil {
		return false
	}
	var ygg util.YggdrasilError
	if errors.As(err, &ygg) {
		return ygg.Status == http.StatusTooManyRequests
	}
	return false
}

// TestLoginIPRateLimitBlocksUsernameRotation ensures that an attacker who
// rotates the username on every attempt from a single IP eventually gets
// throttled. Prior to the fix, the limiter was keyed only on the username, so
// an attacker could spend an unbounded amount of bcrypt CPU by simply varying
// the username on each attempt.
func TestLoginIPRateLimitBlocksUsernameRotation(t *testing.T) {
	userService := newLoginTestService(t)

	const attempts = 50
	const ip = "10.0.0.42"
	throttled := false
	for i := 0; i < attempts; i++ {
		username := fmt.Sprintf("nonexistent_%d@test.com", i)
		_, err := userService.Login(username, "wrong", nil, false, ip)
		if isTooManyRequests(err) {
			throttled = true
			break
		}
	}
	if !throttled {
		t.Fatalf("Expected at least one of %d rotating-username attempts from a single IP to be rate-limited, but none were", attempts)
	}
}

// TestLoginPerUsernameFirstAttemptCountsTowardsBurst ensures that the first
// login attempt for a given username actually consumes a token from the
// rate-limiter, instead of being granted for free. The per-username limiter
// uses burst=3. With the fix, the 4th attempt must be throttled (1+1+1 fill
// the bucket, 4th finds it empty). Pre-fix the first attempt was free, so
// 4 attempts all succeeded and only the 5th was throttled — a loop of 5
// would pass under both behaviours. We loop exactly 4 attempts to make the
// bug observable: pre-fix sees 0 throttles, fixed sees the 4th throttled.
func TestLoginPerUsernameFirstAttemptCountsTowardsBurst(t *testing.T) {
	userService := newLoginTestService(t)

	// Use a different IP per attempt so the IP-level limiter (with a higher
	// burst) cannot mask the per-username limiter behaviour we're testing.
	const username = "victim@test.com"
	const attempts = 4 // = burst+1; if first-attempt is free we never throttle here
	throttledOn := 0
	for i := 0; i < attempts; i++ {
		ip := fmt.Sprintf("10.1.0.%d", i+1)
		_, err := userService.Login(username, "wrong", nil, false, ip)
		if isTooManyRequests(err) {
			throttledOn = i + 1
			break
		}
	}
	if throttledOn == 0 {
		t.Fatalf("Expected per-username rate limiter to throttle within %d attempts, but none were throttled (first-attempt-free bug regressed)", attempts)
	}
	if throttledOn != 4 {
		t.Fatalf("Expected throttling on attempt #4 (burst=3 + first attempt consumed), got throttle on attempt #%d", throttledOn)
	}
}

// TestLoginAllowsLegitimateAttemptFromFreshIP ensures the IP-level rate
// limiter does not accidentally block a single legitimate login from a fresh
// IP address (regression guard for the rate-limit hardening).
func TestLoginAllowsLegitimateAttemptFromFreshIP(t *testing.T) {
	userService := newLoginTestService(t)
	_, err := userService.Login("nobody@test.com", "wrong", nil, false, "10.2.0.1")
	if isTooManyRequests(err) {
		t.Fatalf("First login from a fresh IP must not be rate-limited, got 429: %v", err)
	}
}

// TestSendEmailDoesNotPoisonLoginIPLimiter is a regression test for a key
// collision between the email-send IP limiter and the login IP limiter:
// both used to be stored under "ip:<addr>" in the same LRU cache, but with
// very different rps/burst configurations (email: 0.02/1, login: 0.5/10).
// Because the limiter is created by the first caller and reused thereafter,
// a single SendEmail (e.g. during Register) would seed the limiter at
// burst=1, then immediately exhaust it — leaving the next legitimate login
// from the same IP throttled to 429.
//
// The fix is to namespace the email-rate keys distinctly so the two
// limiters never collide.
func TestSendEmailDoesNotPoisonLoginIPLimiter(t *testing.T) {
	userService := newLoginTestService(t).(*userServiceImpl)
	const ip = "10.3.0.1"

	// Simulate SendEmail's IP-level rate-limit check. With SMTP disabled in
	// the helper above this is the same code path Register would invoke
	// when SMTP is enabled. After this call the strict email limiter has
	// already consumed its only token.
	if !userService.allowEmail("ip:" + ip) {
		t.Fatalf("allowEmail first call should be allowed for a fresh IP")
	}

	// A subsequent Login from the same IP must NOT be throttled: the login
	// IP limiter has burst=10 and this is the very first login attempt.
	if !userService.allowIP(ip) {
		t.Fatalf("allowIP after allowEmail must not be throttled: the email-send and login IP limiters must not share a key")
	}
}

// TestGenerateOneKeyPairSuccess verifies that the extracted helper produces a
// non-empty PEM-encoded RSA key pair on the happy path.
func TestGenerateOneKeyPairSuccess(t *testing.T) {
	kp, err := generateOneKeyPair()
	if err != nil {
		t.Fatalf("generateOneKeyPair returned error: %v", err)
	}
	if !strings.Contains(kp.PrivateKey, "BEGIN RSA PRIVATE KEY") {
		t.Errorf("expected PEM-encoded private key, got: %q", kp.PrivateKey)
	}
	if !strings.Contains(kp.PublicKey, "BEGIN RSA PUBLIC KEY") {
		t.Errorf("expected PEM-encoded public key, got: %q", kp.PublicKey)
	}
}

// TestGenKeyPairRecoversFromFailureWithoutClosingChannel verifies the bug fix:
// if RSA key generation fails transiently, the genKeyPair goroutine must NOT
// panic the whole process and must NOT close u.keyPairCh (which would
// permanently break getProfileKey). Instead it should back off, retry, and
// eventually deliver a key pair once generation succeeds again.
func TestGenKeyPairRecoversFromFailureWithoutClosingChannel(t *testing.T) {
	// First two calls fail, third succeeds. If the goroutine panics or closes
	// the channel on failure, the receive below will observe ok=false or the
	// test will crash. The back-off is shrunk so the test is fast.
	var calls int32
	restore := setGenKeyPairHooksForTest(func() (ProfileKeyPair, error) {
		n := atomic.AddInt32(&calls, 1)
		if n <= 2 {
			return ProfileKeyPair{}, errors.New("synthetic rsa failure")
		}
		return ProfileKeyPair{
			PrivateKey: "test-private",
			PublicKey:  "test-public",
		}, nil
	}, time.Millisecond)
	defer restore()

	// Build a minimal userServiceImpl and run genKeyPair in a goroutine.
	u := &userServiceImpl{
		keyPairCh: make(chan dto.ProfileKeyPair, 1),
	}
	go u.genKeyPair()

	select {
	case kp, ok := <-u.keyPairCh:
		if !ok {
			t.Fatal("keyPairCh was closed on failure; goroutine must recover without closing the channel")
		}
		if kp.PrivateKey != "test-private" || kp.PublicKey != "test-public" {
			t.Fatalf("unexpected key pair received: %+v", kp)
		}
		if got := atomic.LoadInt32(&calls); got < 3 {
			t.Fatalf("expected at least 3 calls (2 failures + 1 success), got %d", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keyPairCh; goroutine likely died on the first failure")
	}
}

// TestGenKeyPairRecoversFromPanicWithoutHanging verifies the deeper bug fix:
// even when generateOneKeyPair PANICS (not just returns an error), the
// goroutine must recover per-iteration and continue producing keys, rather
// than letting the panic unwind the for-loop and silently leave the channel
// orphaned. The earlier function-level defer recover would have hung the
// goroutine here — the channel was never closed and getProfileKey blocks
// forever on <-u.keyPairCh, turning "crash the process" into "silent hang".
func TestGenKeyPairRecoversFromPanicWithoutHanging(t *testing.T) {
	var calls int32
	restore := setGenKeyPairHooksForTest(func() (ProfileKeyPair, error) {
		n := atomic.AddInt32(&calls, 1)
		if n <= 2 {
			panic("synthetic rsa panic")
		}
		return ProfileKeyPair{
			PrivateKey: "after-panic-private",
			PublicKey:  "after-panic-public",
		}, nil
	}, time.Millisecond)
	defer restore()

	u := &userServiceImpl{
		keyPairCh: make(chan dto.ProfileKeyPair, 1),
	}
	go u.genKeyPair()

	select {
	case kp, ok := <-u.keyPairCh:
		if !ok {
			t.Fatal("keyPairCh was closed after panic; goroutine must recover without closing the channel")
		}
		if kp.PrivateKey != "after-panic-private" {
			t.Fatalf("unexpected key pair received after panic: %+v", kp)
		}
		if got := atomic.LoadInt32(&calls); got < 3 {
			t.Fatalf("expected at least 3 calls (2 panics + 1 success), got %d", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keyPairCh after panic; goroutine exited and orphaned the channel")
	}
}

// TestRegisterLogsSendEmailFailures guards against a silent-failure pattern:
// Register used to invoke `_ = u.SendEmail(...)`, discarding any error. That
// meant that misconfigured SMTP (bad host, unauthenticated server expecting
// auth, broken templates referencing fields that don't exist on the template
// data, etc.) would silently leave the user stuck at EmailVerified=false
// with no operational signal. The pre-existing-and-still-broken bundled
// templates referencing {{.ServerName}} were the original motivating case.
//
// The fix replaces the discard with a log call so operators can spot the
// breakage at first use instead of having to attach a debugger.
func TestRegisterLogsSendEmailFailures(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}); err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Bogus template guarantees SendTokenEmail fails at template.Execute time,
	// well before any SMTP connection — so the test does not need a fake SMTP
	// server and runs hermetically.
	smtpConfig := &SmtpConfig{
		Enabled:               true,
		SmtpServer:            "localhost",
		SmtpPort:              25,
		EmailFrom:             "test@example.com",
		TitlePrefix:           "[Test]",
		RegisterTemplate:      "broken: {{.DoesNotExist}}",
		ResetPasswordTemplate: "Reset {{.AccessToken}}",
	}
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, smtpConfig)
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	userService := NewUserService(tokenService, regTokenService, db, profileKeyCache, nil, false)

	// Capture stdlib log output.
	var buf bytes.Buffer
	origOut := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	}()

	// Register must still succeed (user row is created); the email failure
	// is an operational concern, not a registration-blocking error.
	if _, err := userService.Register(context.Background(),
		"verbose@example.com", "password123", "VerboseUser", "127.0.0.1"); err != nil {
		t.Fatalf("Register returned error: %v", err)
	}

	logged := buf.String()
	if logged == "" {
		t.Fatal("Register silently swallowed SendEmail failure (log was empty); the email pipeline should announce its own breakage")
	}
	if !strings.Contains(logged, "SendEmail") && !strings.Contains(logged, "send") {
		t.Errorf("log output did not mention the email send path; got: %q", logged)
	}
	if !strings.Contains(logged, "DoesNotExist") {
		t.Errorf("log output did not surface the underlying template error; got: %q", logged)
	}
}

// Helper function to check if string contains substring
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) && (s[:len(substr)] == substr || s[len(s)-len(substr):] == substr || containsMiddle(s, substr)))
}

func containsMiddle(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// TestAllowSharesOneLimiterOnColdKey covers a read-modify-write hole in allow():
// Get-miss → NewLimiter → Add is not atomic, so a burst of concurrent requests
// on a key that is not in the LRU yet each built their own full bucket and each
// got a token — the last Add then won, discarding the tokens the others had
// consumed. For allowIP (burst 10) that means one cold start could admit far
// more than 10 bcrypt-amplified login attempts. golang-lru is mutex-protected,
// so this never showed up under -race; only the admitted count betrays it.
func TestAllowSharesOneLimiterOnColdKey(t *testing.T) {
	limitCache, err := lru.New(128)
	if err != nil {
		t.Fatalf("lru.New: %v", err)
	}
	u := &userServiceImpl{limitLruCache: limitCache}

	const (
		burst      = 3
		goroutines = 64
	)
	// 0.1 rps：测试窗口内不会有令牌再生，放行数应当严格等于 burst。
	var (
		allowed int32
		wg      sync.WaitGroup
	)
	start := make(chan struct{})
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			if u.allow("cold-key", 0.1, burst) {
				atomic.AddInt32(&allowed, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := atomic.LoadInt32(&allowed); got > burst {
		t.Errorf("allow() admitted %d of %d concurrent requests, want at most burst=%d", got, goroutines, burst)
	}
}

func TestRegisterValidatesFormatBeforeUpstreamAndRejectsLongPassword(t *testing.T) {
	var upstreamHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	upstream, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "mojang", LookupByNameURL: srv.URL + "/{username}", Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	u := newLoginTestService(t).(*userServiceImpl)
	u.upstreamService = upstream

	// Invalid email must fail before hitting upstream.
	if _, err := u.Register(context.Background(), "not-an-email", "password123", "ValidName", "192.0.2.1"); err == nil {
		t.Fatal("expected invalid email to be rejected")
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for invalid format, got %d", upstreamHits.Load())
	}

	// Password longer than 72 bytes must return IllegalArgumentException (400) before hitting upstream.
	var apiErr util.YggdrasilError
	if _, err := u.Register(context.Background(), "valid@example.com", strings.Repeat("a", 73), "ValidName", "192.0.2.1"); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("long password returned %v, want 400 IllegalArgumentException", err)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for >72 byte password, got %d", upstreamHits.Load())
	}
}

func TestSendEmailDisabledWhenSMTPOff(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	if _, err := u.Register(context.Background(), "nosmtp@example.com", "password123", "NoSmtpUser", "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	var apiErr util.YggdrasilError
	if err := u.SendEmail("nosmtp@example.com", ResetPasswordToken, "192.0.2.1"); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("SendEmail with SMTP disabled returned %v, want 403 ForbiddenOperationError", err)
	}
}

func TestVerifyEmailPreservesTokenUntilDBUpdateSucceeds(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	regCache := cache.NewMemoryCache[model.RegToken](16)
	u.regTokenService = NewRegTokenService(regCache, &SmtpConfig{Enabled: true})

	tok := model.NewRegToken("verify@example.com")
	tok.Type = uint(RegisterToken)
	if err := regCache.Set(tok.AccessToken, tok, regTokenTTL); err != nil {
		t.Fatal(err)
	}

	// User does not exist yet -> VerifyEmail fails, token must NOT be consumed yet.
	if err := u.VerifyEmail(tok.AccessToken); err == nil {
		t.Fatal("expected VerifyEmail to fail when user does not exist")
	}
	if _, ok := regCache.Get(tok.AccessToken); !ok {
		t.Fatal("token was consumed before DB update succeeded")
	}

	// Create user, retry VerifyEmail -> succeeds and consumes token.
	user := model.User{ID: uuid.New(), Email: "verify@example.com", ProfileName: "VerifyUser", EmailVerified: false}
	if err := u.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	if err := u.VerifyEmail(tok.AccessToken); err != nil {
		t.Fatalf("VerifyEmail failed after user created: %v", err)
	}
	if _, ok := regCache.Get(tok.AccessToken); ok {
		t.Fatal("token should be consumed after VerifyEmail succeeds")
	}
}

func TestChangeProfilePreservesLatestTexturesInTokenCache(t *testing.T) {
	u := newLoginTestService(t).(*userServiceImpl)
	if _, err := u.Register(context.Background(), "rename@example.com", "password123", "OldNick", "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	loginResp, err := u.Login("rename@example.com", "password123", nil, false, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a skin being written to DB without updating the old token snapshot.
	if err := u.db.Model(&model.User{}).Where("email = ?", "rename@example.com").
		Update("serialized_textures", `{"SKIN":"abc123"}`).Error; err != nil {
		t.Fatal(err)
	}
	if err := u.ChangeProfile(context.Background(), loginResp.AccessToken, nil, "NewNick"); err != nil {
		t.Fatalf("ChangeProfile failed: %v", err)
	}
	tok, ok := u.tokenService.GetToken(loginResp.AccessToken)
	if !ok {
		t.Fatal("expected token to remain in cache")
	}
	if tok.SelectedProfile.Name != "NewNick" || tok.SelectedProfile.Textures["SKIN"] != "abc123" {
		t.Fatalf("expected updated name and preserved SKIN texture, got %+v", tok.SelectedProfile)
	}
}

func TestQueryProfileWrapsUpstreamErrorAsServiceUnavailable(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()

	upstream, err := NewUpstreamService(&util.UpstreamConfig{PoolSize: 2, RetryInterval: 100, RecoveryTimeout: 60000}, []*util.UpstreamServiceConfig{
		{Id: "bad", ProfileURL: failing.URL + "/{uuid}", Timeout: 2000},
	})
	if err != nil {
		t.Fatal(err)
	}
	u := newLoginTestService(t).(*userServiceImpl)
	u.upstreamService = upstream

	resp, err := u.QueryProfile(context.Background(), uuid.New(), true, "https://example.test/textures")
	var apiErr util.YggdrasilError
	if resp != nil || !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("QueryProfile returned (%+v, %v), want 503 YggdrasilError", resp, err)
	}
}
