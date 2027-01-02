package router

import (
	"bytes"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/service"
)

type profileKeyServiceStub struct {
	service.UserService
	token string
}

func (s *profileKeyServiceStub) ProfileKey(accessToken string) (*dto.ProfileKeyResponse, error) {
	s.token = accessToken
	return &dto.ProfileKeyResponse{}, nil
}

func TestProfileKeyRequiresBearerAuthorization(t *testing.T) {
	for _, tc := range []struct {
		header string
		status int
		token  string
	}{
		{"", http.StatusUnauthorized, ""},
		{"Basic test-token", http.StatusUnauthorized, ""},
		{"Bearer", http.StatusUnauthorized, ""},
		{"Bearer test-token extra", http.StatusUnauthorized, ""},
		{"bearer test-token", http.StatusOK, "test-token"},
	} {
		t.Run(tc.header, func(t *testing.T) {
			svc := &profileKeyServiceStub{}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/minecraftservices/player/certificates", nil)
			c.Request.Header.Set("Authorization", tc.header)
			NewUserRouter(svc, "").ProfileKey(c)
			if w.Code != tc.status || svc.token != tc.token {
				t.Fatalf("certificate request returned status %d with token %q, want %d with %q", w.Code, svc.token, tc.status, tc.token)
			}
			if tc.status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Error("certificate endpoint did not request Bearer authentication")
			}
		})
	}
}

type textureServiceStub struct {
	service.TextureService
	token string
}

func (s *textureServiceStub) SetTexture(accessToken string, _ uuid.UUID, _ string, _ string, _ *model.ModelType) error {
	s.token = accessToken
	return nil
}

func (s *textureServiceStub) UploadTexture(accessToken string, _ uuid.UUID, _ io.Reader, _ string, _ *model.ModelType) error {
	s.token = accessToken
	return nil
}

func (s *textureServiceStub) DeleteTexture(accessToken string, _ uuid.UUID, _ string) error {
	s.token = accessToken
	return nil
}

func TestTextureRouterRequiresBearerAuthorization(t *testing.T) {
	id := uuid.New().String()
	cases := []struct {
		header string
		status int
		token  string
	}{
		{"", http.StatusUnauthorized, ""},
		{"Basic xxxxxxxxx", http.StatusUnauthorized, ""},
		{"Bearer", http.StatusUnauthorized, ""},
		{"Bearer tok extra", http.StatusUnauthorized, ""},
		{"bearer valid-token", http.StatusNoContent, "valid-token"},
	}

	for _, tc := range cases {
		t.Run("delete/"+tc.header, func(t *testing.T) {
			svc := &textureServiceStub{}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodDelete, "/api/user/profile/"+id+"/skin", nil)
			c.Request.Header.Set("Authorization", tc.header)
			c.Params = gin.Params{{Key: "uuid", Value: id}, {Key: "textureType", Value: "skin"}}
			NewTextureRouter(svc).DeleteTexture(c)
			c.Writer.WriteHeaderNow()
			if w.Code != tc.status || svc.token != tc.token {
				t.Fatalf("DeleteTexture status=%d token=%q, want status=%d token=%q", w.Code, svc.token, tc.status, tc.token)
			}
			if tc.status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Error("expected WWW-Authenticate: Bearer header")
			}
		})
		t.Run("set/"+tc.header, func(t *testing.T) {
			svc := &textureServiceStub{}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			body := bytes.NewBufferString(`{"url":"https://example.com/skin.png","model":"default"}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/user/profile/"+id+"/skin", body)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("Authorization", tc.header)
			c.Params = gin.Params{{Key: "uuid", Value: id}, {Key: "textureType", Value: "skin"}}
			NewTextureRouter(svc).SetTexture(c)
			c.Writer.WriteHeaderNow()
			if w.Code != tc.status || svc.token != tc.token {
				t.Fatalf("SetTexture status=%d token=%q, want status=%d token=%q", w.Code, svc.token, tc.status, tc.token)
			}
		})
	}
}

func TestSendEmailRejectsUnknownEmailType(t *testing.T) {
	svc := &profileKeyServiceStub{}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/authserver/sendEmail",
		strings.NewReader(`{"email":"user@example.com","emailType":"unknownType"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	NewUserRouter(svc, "").SendEmail(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("SendEmail unknown emailType status=%d, want 400", w.Code)
	}
}

func TestResolveTextureBaseURLFallback(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/sessionserver/session/minecraft/hasJoined", nil)
	c.Request.Host = "auth.example.com:8080"
	c.Request.URL.Scheme = ""
	c.Request.URL.Host = ""

	if got := resolveTextureBaseURL(c, "https://cdn.example.com/"); got != "https://cdn.example.com/textures" {
		t.Errorf("explicit skinRootUrl: got %q", got)
	}
	if got := resolveTextureBaseURL(c, ""); got != "http://auth.example.com:8080/textures" {
		t.Errorf("http fallback: got %q", got)
	}
	c.Request.Header.Set("X-Forwarded-Proto", "https, http")
	if got := resolveTextureBaseURL(c, ""); got != "https://auth.example.com:8080/textures" {
		t.Errorf("forwarded-proto fallback: got %q", got)
	}
	c.Request.Header.Set("X-Forwarded-Proto", "javascript")
	if got := resolveTextureBaseURL(c, ""); got != "http://auth.example.com:8080/textures" {
		t.Errorf("invalid forwarded-proto should fall back to http: got %q", got)
	}
	c.Request.Header.Del("X-Forwarded-Proto")
	c.Request.TLS = &tls.ConnectionState{}
	if got := resolveTextureBaseURL(c, ""); got != "https://auth.example.com:8080/textures" {
		t.Errorf("tls fallback: got %q", got)
	}
}
