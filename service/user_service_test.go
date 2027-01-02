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
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/util"

	"github.com/google/uuid"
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

// fakeNameUpstream records the names which are looked up in the upstream service
type fakeNameUpstream struct {
	IUpstreamService
	lookedUp []string
}

func (f *fakeNameUpstream) LookupByName(_ context.Context, username string) (*dto.UpstreamProfileResponse, error) {
	f.lookedUp = append(f.lookedUp, username)
	return nil, nil
}

func (f *fakeNameUpstream) LookupBulkProfiles(_ context.Context, usernames []string) ([]*dto.ProfileResponse, error) {
	f.lookedUp = append(f.lookedUp, usernames...)
	return nil, nil
}

func newProfileNameTestService(t *testing.T) (UserService, TokenService, *gorm.DB, *fakeNameUpstream) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}
	if err = db.AutoMigrate(&model.User{}); err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}
	regTokenCache := cache.NewCache[model.RegToken](nil, "reg_token", 10000000)
	regTokenService := NewRegTokenService(regTokenCache, &SmtpConfig{Enabled: false})
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](nil, "profile_key", 10000)
	upstream := &fakeNameUpstream{}
	return NewUserService(tokenService, regTokenService, db, profileKeyCache, upstream, false), tokenService, db, upstream
}

func createProfileNameTestUser(t *testing.T, db *gorm.DB, profileName string, createdAt time.Time) model.User {
	user := model.User{
		ID:          uuid.New(),
		CreatedAt:   createdAt,
		Email:       uuid.NewString() + "@example.com",
		ProfileName: profileName,
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}
	return user
}

// TestProfileNameLookupIgnoresCase tests that lookups ignore case and return the stored capitalisation
func TestProfileNameLookupIgnoresCase(t *testing.T) {
	userService, _, db, upstream := newProfileNameTestService(t)
	user := createProfileNameTestUser(t, db, "TestCaps", time.Now())
	expected := dto.ProfileResponse{Id: util.UnsignedString(user.ID), Name: "TestCaps"}

	for _, name := range []string{"TestCaps", "testcaps", "TESTCAPS"} {
		response, err := userService.UsernameToUUID(context.Background(), name)
		if err != nil || response == nil || *response != expected {
			t.Errorf("UsernameToUUID(%q) = %v, %v, want %v", name, response, err, expected)
		}
	}

	responses, err := userService.QueryUUIDs(context.Background(), []string{"testcaps", "TESTCAPS", "Nobody"})
	if err != nil || len(responses) != 1 || responses[0] != expected {
		t.Errorf("QueryUUIDs = %v, %v, want [%v]", responses, err, expected)
	}
	if !slices.Equal(upstream.lookedUp, []string{"Nobody"}) {
		t.Errorf("Expected only unknown names to be sent upstream, got %v", upstream.lookedUp)
	}
}

// TestProfileNameLookupWithCaseDuplicates tests databases which already contain names differing only in case
func TestProfileNameLookupWithCaseDuplicates(t *testing.T) {
	userService, _, db, _ := newProfileNameTestService(t)
	now := time.Now()
	newer := createProfileNameTestUser(t, db, "dupname", now)
	older := createProfileNameTestUser(t, db, "DupName", now.Add(-time.Hour))

	for name, user := range map[string]model.User{"dupname": newer, "DupName": older, "DUPNAME": older} {
		expected := dto.ProfileResponse{Id: util.UnsignedString(user.ID), Name: user.ProfileName}
		response, err := userService.UsernameToUUID(context.Background(), name)
		if err != nil || response == nil || *response != expected {
			t.Errorf("UsernameToUUID(%q) = %v, %v, want %v", name, response, err, expected)
		}
		responses, err := userService.QueryUUIDs(context.Background(), []string{name})
		if err != nil || len(responses) != 1 || responses[0] != expected {
			t.Errorf("QueryUUIDs(%q) = %v, %v, want [%v]", name, responses, err, expected)
		}
	}

	responses, err := userService.QueryUUIDs(context.Background(), []string{"dupname", "DupName"})
	if err != nil || len(responses) != 2 {
		t.Errorf("Expected both exact matches, got %v, %v", responses, err)
	}
}

// TestRegisterProfileNameIgnoresCase tests that names differing only in case can not be registered
func TestRegisterProfileNameIgnoresCase(t *testing.T) {
	userService, _, db, _ := newProfileNameTestService(t)
	createProfileNameTestUser(t, db, "TestCaps", time.Now())

	_, err := userService.Register(context.Background(), "other@example.com", "password123", "testCAPS", "127.0.0.1")
	if expected := util.NewForbiddenOperationError("profileName exist"); err != expected {
		t.Errorf("Expected %v, got %v", expected, err)
	}
}

// TestChangeProfileNameIgnoresCase tests renaming with names differing only in case
func TestChangeProfileNameIgnoresCase(t *testing.T) {
	userService, tokenService, db, upstream := newProfileNameTestService(t)
	user := createProfileNameTestUser(t, db, "TestCaps", time.Now())
	createProfileNameTestUser(t, db, "Other", time.Now())
	token := tokenService.AcquireToken(&user, nil, nil)
	exist := util.NewForbiddenOperationError("profileName exist")

	for _, name := range []string{"oTHER", "TestCaps"} {
		if err := userService.ChangeProfile(context.Background(), token.AccessToken, nil, name); err != exist {
			t.Errorf("ChangeProfile(%q) = %v, want %v", name, err, exist)
		}
	}

	if err := userService.ChangeProfile(context.Background(), token.AccessToken, nil, "testcaps"); err != nil {
		t.Fatalf("Expected to change capitalisation of own name, got: %v", err)
	}
	if len(upstream.lookedUp) != 0 {
		t.Errorf("Expected no upstream lookup, got %v", upstream.lookedUp)
	}
	var saved model.User
	if err := db.First(&saved, user.ID).Error; err != nil {
		t.Fatalf("Failed to find user: %v", err)
	}
	if saved.ProfileName != "testcaps" {
		t.Errorf("Expected profile name testcaps, got %s", saved.ProfileName)
	}
}
