package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"yggdrasil-go/dto"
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
