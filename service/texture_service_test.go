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
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/model"
	"yggdrasil-go/util"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// jsonRoundTripTokenCache simulates Redis behavior: Get always returns a fresh
// pointer decoded from JSON, so in-place mutations of *model.Token from a
// previous Get are NOT visible to a subsequent Get unless the caller writes
// the modified value back via SetWithIndex.
type jsonRoundTripTokenCache struct {
	mu      sync.Mutex
	data    map[string][]byte
	indexes map[string]map[string]struct{}
	keyIdx  map[string]string
}

func newJSONRoundTripTokenCache() *jsonRoundTripTokenCache {
	return &jsonRoundTripTokenCache{
		data:    make(map[string][]byte),
		indexes: make(map[string]map[string]struct{}),
		keyIdx:  make(map[string]string),
	}
}

func (c *jsonRoundTripTokenCache) Get(key string) (*model.Token, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.data[key]
	if !ok {
		return nil, false
	}
	var t model.Token
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, false
	}
	return &t, true
}

func (c *jsonRoundTripTokenCache) Set(key string, value *model.Token, ttl time.Duration) error {
	return c.SetWithIndex(key, value, ttl, "")
}

func (c *jsonRoundTripTokenCache) SetWithIndex(key string, value *model.Token, ttl time.Duration, indexKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if old, ok := c.keyIdx[key]; ok && old != "" && old != indexKey {
		if set := c.indexes[old]; set != nil {
			delete(set, key)
		}
	}
	c.data[key] = raw
	c.keyIdx[key] = indexKey
	if indexKey != "" {
		if c.indexes[indexKey] == nil {
			c.indexes[indexKey] = make(map[string]struct{})
		}
		c.indexes[indexKey][key] = struct{}{}
	}
	return nil
}

func (c *jsonRoundTripTokenCache) Replace(key string, value *model.Token) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.data[key]; !ok {
		return false, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	c.data[key] = raw
	return true, nil
}

func (c *jsonRoundTripTokenCache) Remove(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.data[key]; !ok {
		return false
	}
	if idx := c.keyIdx[key]; idx != "" {
		if set := c.indexes[idx]; set != nil {
			delete(set, key)
		}
	}
	delete(c.data, key)
	delete(c.keyIdx, key)
	return true
}

func (c *jsonRoundTripTokenCache) RemoveWithError(key string) (bool, error) {
	return c.Remove(key), nil
}

func (c *jsonRoundTripTokenCache) RemoveByIndex(indexKey string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	set, ok := c.indexes[indexKey]
	if !ok {
		return nil, nil
	}
	removed := make([]string, 0, len(set))
	for k := range set {
		delete(c.data, k)
		delete(c.keyIdx, k)
		removed = append(removed, k)
	}
	delete(c.indexes, indexKey)
	return removed, nil
}

func (c *jsonRoundTripTokenCache) GetByIndex(indexKey string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	set, ok := c.indexes[indexKey]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	return out
}

// Compile-time interface assertion.
var _ cache.IndexedCache[*model.Token] = (*jsonRoundTripTokenCache)(nil)

// createTestImage creates a simple test image
func createTestImage(width, height int, r, g, b uint8) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	c := color.RGBA{R: r, G: g, B: b, A: 255}
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

// TestSaveTexture_FirstTimeUpload tests reference counting when user uploads texture for the first time
func TestSaveTexture_FirstTimeUpload(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{}, &model.Texture{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create test user without texture
	userId := uuid.New()
	user := model.User{
		ID:            userId,
		Email:         "test@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "TestPlayer",
	}
	profile := model.NewProfile(userId, "TestPlayer", model.STEVE, "")
	user.SetProfile(&profile)
	err = db.Create(&user).Error
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Create texture service
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	textureService := NewTextureService(tokenService, db)

	// Create test image
	testImage := createTestImage(64, 64, 255, 0, 0) // Red image

	// Save texture for first time
	err = textureService.(*textureServiceImpl).saveTexture(&user, testImage, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to save texture: %v", err)
	}

	// Verify texture was created with used = 1
	var texture model.Texture
	hash := model.ComputeTextureId(testImage)
	err = db.First(&texture, "hash = ?", hash).Error
	if err != nil {
		t.Fatalf("Failed to find texture: %v", err)
	}

	if texture.Used != 1 {
		t.Errorf("Expected texture.Used = 1 for first upload, got %d", texture.Used)
	}
}

// TestSaveTexture_MultipleUsersSharedTexture tests reference counting when multiple users use same texture
func TestSaveTexture_MultipleUsersSharedTexture(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{}, &model.Texture{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create texture service
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	textureService := NewTextureService(tokenService, db)

	// Create test image
	testImage := createTestImage(64, 64, 0, 255, 0) // Green image

	// User A uploads texture
	userA := model.User{
		ID:            uuid.New(),
		Email:         "userA@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "PlayerA",
	}
	profileA := model.NewProfile(userA.ID, "PlayerA", model.STEVE, "")
	userA.SetProfile(&profileA)
	err = db.Create(&userA).Error
	if err != nil {
		t.Fatalf("Failed to create userA: %v", err)
	}

	err = textureService.(*textureServiceImpl).saveTexture(&userA, testImage, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to save texture for userA: %v", err)
	}

	// Verify initial reference count
	var texture model.Texture
	hash := model.ComputeTextureId(testImage)
	err = db.First(&texture, "hash = ?", hash).Error
	if err != nil {
		t.Fatalf("Failed to find texture: %v", err)
	}

	if texture.Used != 1 {
		t.Errorf("Expected texture.Used = 1 after userA upload, got %d", texture.Used)
	}

	// User B uploads the same texture
	userB := model.User{
		ID:            uuid.New(),
		Email:         "userB@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "PlayerB",
	}
	profileB := model.NewProfile(userB.ID, "PlayerB", model.STEVE, "")
	userB.SetProfile(&profileB)
	err = db.Create(&userB).Error
	if err != nil {
		t.Fatalf("Failed to create userB: %v", err)
	}

	err = textureService.(*textureServiceImpl).saveTexture(&userB, testImage, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to save texture for userB: %v", err)
	}

	// Verify reference count incremented
	err = db.First(&texture, "hash = ?", hash).Error
	if err != nil {
		t.Fatalf("Failed to find texture after userB upload: %v", err)
	}

	if texture.Used != 2 {
		t.Errorf("Expected texture.Used = 2 after userB upload (shared texture), got %d", texture.Used)
	}
}

// TestSaveTexture_ReplaceTexture tests reference counting when user replaces their texture
func TestSaveTexture_ReplaceTexture(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{}, &model.Texture{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create texture service
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	textureService := NewTextureService(tokenService, db)

	// Create test images
	testImage1 := createTestImage(64, 64, 255, 0, 0) // Red
	testImage2 := createTestImage(64, 64, 0, 0, 255) // Blue

	// Create user with initial texture
	user := model.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "TestPlayer",
	}
	profile := model.NewProfile(user.ID, "TestPlayer", model.STEVE, "")
	user.SetProfile(&profile)
	err = db.Create(&user).Error
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Upload first texture
	err = textureService.(*textureServiceImpl).saveTexture(&user, testImage1, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to save first texture: %v", err)
	}

	hash1 := model.ComputeTextureId(testImage1)
	var texture1 model.Texture
	err = db.First(&texture1, "hash = ?", hash1).Error
	if err != nil {
		t.Fatalf("Failed to find first texture: %v", err)
	}

	if texture1.Used != 1 {
		t.Errorf("Expected first texture.Used = 1, got %d", texture1.Used)
	}

	// Replace with second texture
	err = textureService.(*textureServiceImpl).saveTexture(&user, testImage2, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to save second texture: %v", err)
	}

	// Verify first texture was deleted (used < 2)
	err = db.First(&texture1, "hash = ?", hash1).Error
	if err == nil {
		t.Error("Expected first texture to be deleted, but it still exists")
	}

	// Verify second texture has used = 1
	hash2 := model.ComputeTextureId(testImage2)
	var texture2 model.Texture
	err = db.First(&texture2, "hash = ?", hash2).Error
	if err != nil {
		t.Fatalf("Failed to find second texture: %v", err)
	}

	if texture2.Used != 1 {
		t.Errorf("Expected second texture.Used = 1, got %d", texture2.Used)
	}
}

// TestSaveTexture_ReuploadSameTexture tests that re-uploading same texture doesn't increment count
func TestSaveTexture_ReuploadSameTexture(t *testing.T) {
	// Setup in-memory database
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate schema
	err = db.AutoMigrate(&model.User{}, &model.Texture{})
	if err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	// Create texture service
	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	textureService := NewTextureService(tokenService, db)

	// Create test image
	testImage := createTestImage(64, 64, 255, 255, 0) // Yellow

	// Create user
	user := model.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "TestPlayer",
	}
	profile := model.NewProfile(user.ID, "TestPlayer", model.STEVE, "")
	user.SetProfile(&profile)
	err = db.Create(&user).Error
	if err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Upload texture first time
	err = textureService.(*textureServiceImpl).saveTexture(&user, testImage, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to save texture first time: %v", err)
	}

	hash := model.ComputeTextureId(testImage)
	var texture model.Texture
	err = db.First(&texture, "hash = ?", hash).Error
	if err != nil {
		t.Fatalf("Failed to find texture: %v", err)
	}

	initialUsed := texture.Used
	if initialUsed != 1 {
		t.Errorf("Expected texture.Used = 1 after first upload, got %d", initialUsed)
	}

	// Re-upload same texture
	err = textureService.(*textureServiceImpl).saveTexture(&user, testImage, "SKIN", nil)
	if err != nil {
		t.Fatalf("Failed to re-upload texture: %v", err)
	}

	// Verify reference count did NOT increment
	err = db.First(&texture, "hash = ?", hash).Error
	if err != nil {
		t.Fatalf("Failed to find texture after re-upload: %v", err)
	}

	if texture.Used != initialUsed {
		t.Errorf("Expected texture.Used to remain %d after re-upload, got %d", initialUsed, texture.Used)
	}
}

// setupTextureServiceForSSRF wires a fresh in-memory DB + token + service and
// returns everything the SSRF tests need.
func setupTextureServiceForSSRF(t *testing.T) (TextureService, *model.Token, uuid.UUID) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Texture{}); err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	userId := uuid.New()
	user := model.User{
		ID:            userId,
		Email:         "ssrf@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "SSRFPlayer",
	}
	profile := model.NewProfile(userId, "SSRFPlayer", model.STEVE, "")
	user.SetProfile(&profile)
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	tokenCache := cache.NewIndexedCache[*model.Token](nil, "token", 10000000)
	tokenService := NewTokenService(tokenCache)
	textureService := NewTextureService(tokenService, db)
	token, err := tokenService.AcquireToken(&user, nil, &profile)
	if err != nil {
		t.Fatal(err)
	}
	return textureService, token, userId
}

// TestSetTexture_RejectsSSRFTarget guards against
// regressing the loopback/private-IP filter on SetTexture.
func TestSetTexture_RejectsSSRFTarget(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	textureService, token, profileId := setupTextureServiceForSSRF(t)

	err := textureService.SetTexture(token.AccessToken, profileId, srv.URL+"/skin.png", "SKIN", nil)
	if err == nil {
		t.Fatal("expected SetTexture to reject loopback URL, got nil error")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "blocked") &&
		!strings.Contains(strings.ToLower(err.Error()), "host") {
		t.Errorf("expected SSRF-related error, got %v", err)
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Errorf("expected SSRF mock to receive 0 requests, got %d", atomic.LoadInt32(&hits))
	}
}

// TestSetTexture_RejectsNonHTTPScheme verifies file:// and similar schemes are blocked.
func TestSetTexture_RejectsNonHTTPScheme(t *testing.T) {
	textureService, token, profileId := setupTextureServiceForSSRF(t)
	err := textureService.SetTexture(token.AccessToken, profileId, "file:///etc/passwd", "SKIN", nil)
	if err == nil {
		t.Fatal("expected SetTexture to reject file:// URL, got nil error")
	}
}

// TestSetTexture_AllowsLegitimateURL verifies SSRF guard does not break the
// happy path. We re-enable loopback by overriding the IsHostBlocked hook so
// httptest.NewServer (always 127.0.0.1) is reachable.
func TestSetTexture_AllowsLegitimateURL(t *testing.T) {
	// Serve a real PNG so the texture pipeline accepts it.
	pngBuf := bytes.Buffer{}
	if err := png.Encode(&pngBuf, createTestImage(64, 64, 10, 20, 30)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	body := pngBuf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", "")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	// Permit loopback for this test only — must override BOTH the entry
	// hostname check and the transport-level dial/redirect IP check, since
	// the SSRF dial guard refuses 127.0.0.1 by default.
	t.Cleanup(util.SetHostBlockerForTest(func(string) bool { return false }))
	t.Cleanup(util.SetAddrBlockerForTest(func(net.IP) bool { return false }))

	textureService, token, profileId := setupTextureServiceForSSRF(t)
	if err := textureService.SetTexture(token.AccessToken, profileId, srv.URL+"/skin.png", "SKIN", nil); err != nil {
		t.Fatalf("expected SetTexture to succeed for legitimate URL, got %v", err)
	}
}

// setupTextureServiceWithRedisLikeCache mirrors setupTextureServiceForSSRF but
// wires a JSON-serializing token cache to mimic the Redis adapter. Under this
// cache, in-place mutations to *model.Token returned from Get are NOT
// observable on subsequent Gets -- only an explicit replacement (i.e. going
// through TokenService.UpdateProfile) persists changes.
func setupTextureServiceWithRedisLikeCache(t *testing.T) (TextureService, TokenService, *model.Token, model.User) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to connect to database: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Texture{}); err != nil {
		t.Fatalf("Failed to migrate database: %v", err)
	}

	userId := uuid.New()
	user := model.User{
		ID:            userId,
		Email:         "redis@example.com",
		Password:      "hashedpassword",
		EmailVerified: true,
		ProfileName:   "RedisPlayer",
	}
	profile := model.NewProfile(userId, "RedisPlayer", model.STEVE, "")
	user.SetProfile(&profile)
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	tokenService := NewTokenService(newJSONRoundTripTokenCache())
	textureService := NewTextureService(tokenService, db)
	token, err := tokenService.AcquireToken(&user, nil, &profile)
	if err != nil {
		t.Fatal(err)
	}
	return textureService, tokenService, token, user
}

// TestUploadTexture_PersistsToTokenCache reproduces the bug where UploadTexture
// mutated the token pointer in-place. Under a Redis-like (JSON serializing)
// cache, the mutation is lost on the next Get unless the service explicitly
// writes the updated profile back via TokenService.UpdateProfile.
func TestUploadTexture_PersistsToTokenCache(t *testing.T) {
	textureService, tokenService, token, user := setupTextureServiceWithRedisLikeCache(t)

	pngBuf := bytes.Buffer{}
	if err := png.Encode(&pngBuf, createTestImage(64, 64, 33, 44, 55)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := textureService.UploadTexture(token.AccessToken, user.ID, &pngBuf, "SKIN", nil); err != nil {
		t.Fatalf("UploadTexture failed: %v", err)
	}

	refreshed, ok := tokenService.GetToken(token.AccessToken)
	if !ok {
		t.Fatalf("expected token to still be present in cache after UploadTexture")
	}
	if _, ok := refreshed.SelectedProfile.Textures["SKIN"]; !ok {
		t.Fatalf("expected token cache to reflect uploaded SKIN texture, got Textures=%v", refreshed.SelectedProfile.Textures)
	}
}

// TestSetTexture_PersistsToTokenCache exercises the same bug via SetTexture.
func TestSetTexture_PersistsToTokenCache(t *testing.T) {
	pngBuf := bytes.Buffer{}
	if err := png.Encode(&pngBuf, createTestImage(64, 64, 11, 22, 33)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	body := pngBuf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	t.Cleanup(util.SetHostBlockerForTest(func(string) bool { return false }))
	t.Cleanup(util.SetAddrBlockerForTest(func(net.IP) bool { return false }))

	textureService, tokenService, token, user := setupTextureServiceWithRedisLikeCache(t)
	if err := textureService.SetTexture(token.AccessToken, user.ID, srv.URL+"/skin.png", "SKIN", nil); err != nil {
		t.Fatalf("SetTexture failed: %v", err)
	}

	refreshed, ok := tokenService.GetToken(token.AccessToken)
	if !ok {
		t.Fatalf("expected token to still be present in cache after SetTexture")
	}
	if _, ok := refreshed.SelectedProfile.Textures["SKIN"]; !ok {
		t.Fatalf("expected token cache to reflect SetTexture SKIN, got Textures=%v", refreshed.SelectedProfile.Textures)
	}
}

// TestDeleteTexture_PersistsToTokenCache verifies that DeleteTexture writes the
// removed-texture state back to the token cache (not just an in-place mutation).
// We pre-seed the cache with a token whose SelectedProfile already references a
// SKIN hash so the bug -- mutating only the returned *Token pointer -- becomes
// observable: under the buggy code the cache copy retains "SKIN", under the
// fix the cache reflects the deletion via UpdateProfile.
func TestDeleteTexture_PersistsToTokenCache(t *testing.T) {
	textureService, tokenService, token, user := setupTextureServiceWithRedisLikeCache(t)

	// Upload a texture so the DB has it and the user.Profile() reflects it.
	pngBuf := bytes.Buffer{}
	if err := png.Encode(&pngBuf, createTestImage(64, 64, 77, 88, 99)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := textureService.UploadTexture(token.AccessToken, user.ID, &pngBuf, "SKIN", nil); err != nil {
		t.Fatalf("UploadTexture failed: %v", err)
	}

	// Sanity check (and prerequisite): cache should now reflect the upload
	// (this is the SetTexture/UploadTexture path of the same bug; it is
	// asserted separately, but here we also need it so the DeleteTexture
	// regression assertion is meaningful -- "SKIN" must be present before
	// deletion for the in-place-mutation bug to manifest as a stale entry.)
	seeded, ok := tokenService.GetToken(token.AccessToken)
	if !ok {
		t.Fatalf("expected token in cache after UploadTexture seed")
	}
	if _, ok := seeded.SelectedProfile.Textures["SKIN"]; !ok {
		t.Fatalf("seed precondition failed: cache should contain SKIN before DeleteTexture, got Textures=%v", seeded.SelectedProfile.Textures)
	}

	if err := textureService.DeleteTexture(token.AccessToken, user.ID, "SKIN"); err != nil {
		t.Fatalf("DeleteTexture failed: %v", err)
	}

	refreshed, ok := tokenService.GetToken(token.AccessToken)
	if !ok {
		t.Fatalf("expected token to still be present in cache after DeleteTexture")
	}
	if _, exists := refreshed.SelectedProfile.Textures["SKIN"]; exists {
		t.Fatalf("expected SKIN to be removed from token cache after DeleteTexture, got Textures=%v", refreshed.SelectedProfile.Textures)
	}
}

// TestSetTexture_DoesNotOverwriteConcurrentPasswordResetOrRename verifies that
// SetTexture updates only texture columns and reloads the user inside the
// transaction, so a password reset or profile rename that completes while the
// skin image is being downloaded is never silently reverted.
func TestSetTexture_DoesNotOverwriteConcurrentPasswordResetOrRename(t *testing.T) {
	pngBuf := bytes.Buffer{}
	if err := png.Encode(&pngBuf, createTestImage(64, 64, 12, 34, 56)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	body := pngBuf.Bytes()

	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(downloadStarted)
		<-releaseDownload
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	t.Cleanup(util.SetHostBlockerForTest(func(string) bool { return false }))
	t.Cleanup(util.SetAddrBlockerForTest(func(net.IP) bool { return false }))

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&model.User{}, &model.Texture{}); err != nil {
		t.Fatal(err)
	}

	userId := uuid.New()
	user := model.User{
		ID:                   userId,
		Email:                "race@example.com",
		Password:             "old-hash",
		EmailVerified:        true,
		PasswordResetVersion: 0,
		ProfileName:          "OldName",
	}
	profile := model.NewProfile(userId, "OldName", model.STEVE, "")
	user.SetProfile(&profile)
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	tokenService := NewTokenService(newJSONRoundTripTokenCache())
	textureService := NewTextureService(tokenService, db)
	token, err := tokenService.AcquireToken(&user, nil, &profile)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- textureService.SetTexture(token.AccessToken, userId, srv.URL+"/skin.png", "SKIN", nil)
	}()

	<-downloadStarted
	// Simulate a concurrent password reset + profile rename while the image is downloading.
	if err := db.Model(&model.User{}).Where("id = ?", userId).Updates(map[string]any{
		"password":               "new-hash",
		"password_reset_version": 1,
		"profile_name":           "NewName",
	}).Error; err != nil {
		t.Fatal(err)
	}
	close(releaseDownload)

	if err := <-done; err != nil {
		t.Fatalf("SetTexture failed: %v", err)
	}

	var stored model.User
	if err := db.First(&stored, userId).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Password != "new-hash" || stored.PasswordResetVersion != 1 || stored.ProfileName != "NewName" {
		t.Fatalf("SetTexture reverted concurrent updates: password=%q version=%d name=%q",
			stored.Password, stored.PasswordResetVersion, stored.ProfileName)
	}
	storedProfile, err := stored.Profile()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := storedProfile.Textures["SKIN"]; !ok {
		t.Fatalf("expected SKIN texture to be saved, got %v", storedProfile.Textures)
	}
}

// TestSetTexture_RejectsRevokedTokenDuringDownload verifies that revoking the
// session while the outbound download is in-flight prevents DB writes.
func TestSetTexture_RejectsRevokedTokenDuringDownload(t *testing.T) {
	pngBuf := bytes.Buffer{}
	if err := png.Encode(&pngBuf, createTestImage(64, 64, 21, 43, 65)); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	body := pngBuf.Bytes()

	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(downloadStarted)
		<-releaseDownload
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	t.Cleanup(util.SetHostBlockerForTest(func(string) bool { return false }))
	t.Cleanup(util.SetAddrBlockerForTest(func(net.IP) bool { return false }))

	textureService, tokenService, token, user := setupTextureServiceWithRedisLikeCache(t)

	done := make(chan error, 1)
	go func() {
		done <- textureService.SetTexture(token.AccessToken, user.ID, srv.URL+"/skin.png", "SKIN", nil)
	}()

	<-downloadStarted
	tokenService.RemoveToken(token)
	close(releaseDownload)

	if err := <-done; err == nil {
		t.Fatal("expected SetTexture to fail after token was revoked during download")
	}
}
