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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/util"
)

type UserService interface {
	Register(ctx context.Context, username, password, profileName, ip string) (*dto.UserResponse, error)
	Login(username string, password string, clientToken *string, requestUser bool, ip string) (*dto.LoginResponse, error)
	ChangeProfile(ctx context.Context, accessToken string, clientToken *string, changeTo string) error
	Refresh(accessToken string, clientToken *string, requestUser bool, selectedProfile *dto.ProfileResponse) (*dto.LoginResponse, error)
	Validate(accessToken string, clientToken *string) error
	Invalidate(accessToken string) error
	Signout(username string, password string, ip string) error
	UsernameToUUID(ctx context.Context, username string) (*dto.ProfileResponse, error)
	UUIDToUUID(ctx context.Context, profileId uuid.UUID) (*dto.ProfileResponse, error)
	QueryUUIDs(ctx context.Context, usernames []string) ([]dto.ProfileResponse, error)
	QueryProfile(ctx context.Context, profileId uuid.UUID, unsigned bool, textureBaseUrl string) (*dto.CompleteProfileResponse, error)
	ProfileKey(accessToken string) (*dto.ProfileKeyResponse, error)
	SendEmail(email string, tokenType RegTokenType, ip string) error
	VerifyEmail(accessToken string) error
	ResetPassword(email string, password string, accessToken string) error
}

// Response DTOs moved to dto package
type LoginResponse = dto.LoginResponse
type ProfileKeyResponse = dto.ProfileKeyResponse
type ProfileKeyPair = dto.ProfileKeyPair

type userServiceImpl struct {
	tokenService    TokenService
	regTokenService RegTokenService
	db              *gorm.DB
	limitLruCache   *lru.Cache
	profileKeyCache cache.Cache[*dto.ProfileKeyPair]
	keyPairCh       chan dto.ProfileKeyPair
	upstreamService IUpstreamService // Upstream authentication service (optional)
	offlineUUID     bool
}

func NewUserService(tokenService TokenService, regTokenService RegTokenService, db *gorm.DB, profileKeyCache cache.Cache[*dto.ProfileKeyPair], upstreamService IUpstreamService, offlineUUID bool) UserService {
	limitCache, _ := lru.New(10000)
	ch := make(chan ProfileKeyPair, 100)
	userService := userServiceImpl{
		tokenService:    tokenService,
		regTokenService: regTokenService,
		db:              db,
		limitLruCache:   limitCache,
		profileKeyCache: profileKeyCache,
		keyPairCh:       ch,
		upstreamService: upstreamService,
		offlineUUID:     offlineUUID,
	}
	go userService.genKeyPair()
	return &userService
}

// 不用 net/mail.ParseAddress：它接受 "Name <a@b.com>" 和带引号的本地部分。
// 地址会进入邮件头和日志，因此只放行 ASCII 白名单字符，空白与控制字符一律不匹配。
var emailPattern = regexp.MustCompile(`^[\w+-]+(\.[\w+-]+)*@([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

func (u *userServiceImpl) Register(ctx context.Context, username, password, profileName, ip string) (*model.UserResponse, error) {
	if !emailPattern.MatchString(username) || len(password) < 6 || isInvalidProfileName(profileName) {
		return nil, util.NewIllegalArgumentError("bad format(valid email, password longer than 5, profileName longer than 1)")
	}
	if len(password) > 72 { // bcrypt's maximum input length is in bytes.
		return nil, util.NewIllegalArgumentError("bad format(password too long)")
	}
	var count int64
	if err := u.db.Table("users").Where("email = ?", username).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, util.NewForbiddenOperationError("email exist")
	}
	if err := u.db.Table("users").Where("profile_name = ?", profileName).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, util.NewForbiddenOperationError("profileName exist")
	} else if _, err := u.mojangUsernameToUUID(ctx, profileName); err == nil {
		return nil, util.NewForbiddenOperationError("profileName duplicate")
	}
	hashedPass, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	var userID uuid.UUID
	if u.offlineUUID {
		userID = util.OfflineUUIDFromName(profileName)
	} else {
		userID = uuid.New()
	}
	user := model.User{
		ID:       userID,
		Email:    username,
		Password: string(hashedPass),
	}
	profile := model.NewProfile(user.ID, profileName, model.STEVE, "")
	user.SetProfile(&profile)

	// Set email verification status based on SMTP configuration
	if u.regTokenService.IsSmtpEnabled() {
		user.EmailVerified = false
	} else {
		user.EmailVerified = true
	}

	if err := u.db.Create(&user).Error; err != nil {
		return nil, err
	}

	// Only send verification email if SMTP is enabled.
	//
	// 历史上这里写的是 `_ = u.SendEmail(...)`，把发信失败完全吞掉。这放
	// 大了两类很常见的运维坑：(a) 模板里引用了不存在的字段（例如旧版
	// templates/email_*.html 用 {{.ServerName}}/{{.SkinRootUrl}} 而早期
	// 模板上下文里没有这些字段），(b) SMTP 配错（认证 / TLS / 转发）。
	// 用户被卡在 EmailVerified=false 而日志里没有任何线索。
	// Register 仍然成功——账号已经入库，发信失败是运维问题不是注册问题
	// ——但必须把错误打到 log，让运营方第一次撞墙时就能看见。
	if u.regTokenService.IsSmtpEnabled() {
		if err := u.SendEmail(user.Email, RegisterToken, ip); err != nil {
			log.Printf("Register: SendEmail failed for %s: %v", user.Email, err)
		}
	}

	response := user.ToResponse()
	return &response, nil
}

func isInvalidProfileName(name string) bool {
	// To support Unicode (like Chinese) profile name, abandoned treatment.
	return name == "" || strings.ContainsRune(name, ' ') || len(name) <= 1
	//return name == "" || !name.matches("^[0-1a-zA-Z_]{2,16}$");
}

func (u *userServiceImpl) Login(username string, password string, clientToken *string, requestUser bool, ip string) (*LoginResponse, error) {
	if !u.allowIP(ip) || !u.allowUser(username) {
		return nil, util.YggdrasilError{
			Status:       http.StatusTooManyRequests,
			ErrorCode:    "ForbiddenOperationException",
			ErrorMessage: "Forbidden",
		}
	}
	user := model.User{}
	if err := u.db.Where("email = ?", username).First(&user).Error; err == nil {
		if bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password)) == nil {
			var token *model.Token
			err := u.withLockedSessionUser(user.ID, func(current *model.User) error {
				if current.Password != user.Password {
					return util.NewForbiddenOperationError(util.MessageInvalidCredentials)
				}
				if !current.EmailVerified {
					return util.NewForbiddenOperationError("Email not verified")
				}
				user = *current
				var err error
				token, err = u.acquireSessionToken(current, clientToken)
				return err
			})
			if err != nil {
				return nil, err
			}
			simpleResponse := token.SelectedProfile.ToSimpleResponse()
			var response = LoginResponse{
				AccessToken:       token.AccessToken,
				ClientToken:       token.ClientToken,
				AvailableProfiles: []model.ProfileResponse{simpleResponse},
				SelectedProfile:   &simpleResponse,
			}
			userResponse := user.ToResponse()
			if requestUser {
				response.User = &userResponse
			}
			return &response, nil
		}
	}

	return nil, util.NewForbiddenOperationError(util.MessageInvalidCredentials)
}

func (u *userServiceImpl) acquireSessionToken(user *model.User, clientToken *string) (*model.Token, error) {
	token, err := u.tokenService.AcquireToken(user, clientToken, nil)
	if err != nil {
		return nil, sessionStorageError("Unable to issue a session. Try again.", err)
	}
	return token, nil
}

// Session issuance and signout share the database lock taken by a password reset's update.
func (u *userServiceImpl) withLockedSessionUser(id uuid.UUID, use func(*model.User) error) error {
	tx := u.db.Begin()
	if tx.Error != nil {
		return sessionStorageError("Unable to access the session account. Try again.", tx.Error)
	}
	// This transaction only holds a lock and has no changes to commit.
	defer tx.Rollback()
	if tx.Dialector.Name() == "sqlite" {
		// SQLite has no SELECT FOR UPDATE. Start a write transaction before reading.
		if err := tx.Model(&model.User{}).Where("id = ?", id).UpdateColumn("id", gorm.Expr("id")).Error; err != nil {
			return sessionStorageError("Unable to access the session account. Try again.", err)
		}
	}
	var user model.User
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&user, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return util.NewIllegalArgumentError(util.MessageProfileNotFound)
		}
		return sessionStorageError("Unable to access the session account. Try again.", err)
	}
	return use(&user)
}

func sessionStorageError(message string, err error) error {
	log.Printf("%s: %v", message, err)
	return util.YggdrasilError{
		Status:       http.StatusServiceUnavailable,
		ErrorCode:    "ServiceUnavailable",
		ErrorMessage: message,
	}
}

func (u *userServiceImpl) ChangeProfile(ctx context.Context, accessToken string, clientToken *string, changeTo string) error {
	if u.offlineUUID {
		return util.NewForbiddenOperationError(util.MessageOfflineUUIDChangeProfile)
	}
	if u.tokenService.VerifyToken(accessToken, clientToken) != model.Valid {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	token, ok := u.tokenService.GetToken(accessToken)
	if !ok {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	if isInvalidProfileName(changeTo) {
		return util.NewForbiddenOperationError("bad format(profileName longer than 1)")
	}
	user := model.User{}
	err := u.db.First(&user, token.SelectedProfile.Id).Error
	if err != nil {
		return util.NewForbiddenOperationError("User not found")
	}
	var count int64
	if err := u.db.Table("users").Where("profile_name = ?", changeTo).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return util.NewForbiddenOperationError("profileName exist")
	} else if _, err := u.mojangUsernameToUUID(ctx, changeTo); err == nil {
		return util.NewForbiddenOperationError("profileName duplicate")
	}

	if err = u.db.Model(&user).Update("profile_name", changeTo).Error; err != nil {
		return err
	}
	user.ProfileName = changeTo
	freshProfile, err := user.Profile()
	if err == nil {
		u.tokenService.UpdateProfile(user.ID, freshProfile)
	}
	return nil
}

func (u *userServiceImpl) Refresh(accessToken string, clientToken *string, requestUser bool, selectedProfile *model.ProfileResponse) (*LoginResponse, error) {
	if len(accessToken) <= 36 {
		user := model.User{}
		if selectedProfile != nil {
			// 由于当前实现把用户 UUID 作为角色 UUID，所以不支持角色选择，只要选择了就会报错
			return nil, util.NewForbiddenOperationError(util.MessageTokenAlreadyAssigned)
		}
		if u.tokenService.VerifyToken(accessToken, clientToken) == model.Invalid {
			return nil, util.NewForbiddenOperationError(util.MessageInvalidToken)
		}
		token, ok := u.tokenService.GetToken(accessToken)
		if !ok {
			return nil, util.NewForbiddenOperationError(util.MessageInvalidToken)
		}

		var newToken *model.Token
		err := u.withLockedSessionUser(token.SelectedProfile.Id, func(current *model.User) error {
			// The old session may have been revoked while waiting for the account lock.
			if u.tokenService.VerifyToken(accessToken, clientToken) == model.Invalid {
				return util.NewForbiddenOperationError(util.MessageInvalidToken)
			}
			user = *current
			var err error
			newToken, err = u.rotateSessionToken(current, accessToken, clientToken)
			return err
		})
		if err != nil {
			return nil, err
		}
		simpleResponse := newToken.SelectedProfile.ToSimpleResponse()
		var response = LoginResponse{
			AccessToken:       newToken.AccessToken,
			ClientToken:       newToken.ClientToken,
			AvailableProfiles: []model.ProfileResponse{},
			SelectedProfile:   &simpleResponse,
		}
		userResponse := user.ToResponse()
		if requestUser {
			response.User = &userResponse
		}
		return &response, nil
	} else {
		return nil, util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
}

func (u *userServiceImpl) rotateSessionToken(user *model.User, accessToken string, clientToken *string) (*model.Token, error) {
	// Store the replacement first so a failed write leaves the old session usable.
	newToken, err := u.acquireSessionToken(user, clientToken)
	if err != nil {
		return nil, err
	}
	removed, err := u.tokenService.RemoveAccessToken(accessToken)
	if !removed {
		if _, cleanupErr := u.tokenService.RemoveAccessToken(newToken.AccessToken); cleanupErr != nil {
			log.Printf("Refresh: failed to discard an unused replacement session: %v", cleanupErr)
		}
		if err != nil {
			return nil, sessionStorageError("Unable to refresh the session. Try again.", err)
		}
		return nil, util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	if err != nil {
		log.Printf("Refresh: old session revoked, but index cleanup failed: %v", err)
	}
	return newToken, nil
}

func (u *userServiceImpl) Validate(accessToken string, clientToken *string) error {
	if len(accessToken) <= 36 && u.tokenService.VerifyToken(accessToken, clientToken) == model.Valid {
		return nil
	} else {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
}

func (u *userServiceImpl) Invalidate(accessToken string) error {
	if len(accessToken) <= 36 {
		if _, err := u.tokenService.RemoveAccessToken(accessToken); err != nil {
			return sessionStorageError("Unable to invalidate the session. Try again.", err)
		}
		return nil
	}
	return util.NewForbiddenOperationError(util.MessageInvalidToken)
}

func (u *userServiceImpl) Signout(username string, password string, ip string) error {
	if !u.allowIP(ip) || !u.allowUser(username) {
		return util.YggdrasilError{
			Status:       http.StatusTooManyRequests,
			ErrorCode:    "ForbiddenOperationException",
			ErrorMessage: "Forbidden",
		}
	}
	user := model.User{}
	if err := u.db.Where("email = ?", username).First(&user).Error; err == nil {
		if bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password)) == nil {
			return u.withLockedSessionUser(user.ID, func(current *model.User) error {
				if current.Password != user.Password {
					return util.NewForbiddenOperationError(util.MessageInvalidCredentials)
				}
				if err := u.tokenService.RemoveAll(current.ID); err != nil {
					return sessionStorageError("Unable to sign out. Try again.", err)
				}
				return nil
			})
		}
	}
	return util.NewForbiddenOperationError(util.MessageInvalidCredentials)
}

func (u *userServiceImpl) UsernameToUUID(ctx context.Context, username string) (*model.ProfileResponse, error) {
	user := model.User{}
	if result := u.db.Where("profile_name = ?", username).First(&user); result.Error == nil {
		return &model.ProfileResponse{
			Name: user.ProfileName,
			Id:   util.UnsignedString(user.ID),
		}, nil
	} else {
		response, err := u.mojangUsernameToUUID(ctx, username)
		if err != nil {
			return nil, nil
		} else {
			return &response, nil
		}
	}
}

func (u *userServiceImpl) UUIDToUUID(ctx context.Context, profileId uuid.UUID) (*model.ProfileResponse, error) {
	user := model.User{}
	if result := u.db.First(&user, profileId); result.Error == nil {
		return &model.ProfileResponse{
			Name: user.ProfileName,
			Id:   util.UnsignedString(user.ID),
		}, nil
	} else {
		response, err := u.mojangUUIDToUUID(ctx, util.UnsignedString(profileId))
		if err != nil {
			return nil, nil
		} else {
			return &response, nil
		}
	}
}

func (u *userServiceImpl) QueryUUIDs(ctx context.Context, usernames []string) ([]model.ProfileResponse, error) {
	var users []model.User
	var names []string
	if len(usernames) > 10 {
		names = usernames[:10]
	} else {
		names = usernames
	}
	responses := make([]model.ProfileResponse, 0)
	notFoundUsers := make([]string, 0)
	foundUsernames := make(map[string]bool)
	if err := u.db.Table("users").Where("profile_name in ?", names).Find(&users).Error; err == nil {
		for _, user := range users {
			responses = append(responses, model.ProfileResponse{
				Name: user.ProfileName,
				Id:   util.UnsignedString(user.ID),
			})
			foundUsernames[user.ProfileName] = true
		}
		for _, name := range names {
			if !foundUsernames[name] {
				notFoundUsers = append(notFoundUsers, name)
			}
		}
	}
	if len(notFoundUsers) > 0 {
		mojangResponses, _ := u.mojangUsernamesToUUIDs(ctx, notFoundUsers)
		for _, resp := range mojangResponses {
			responses = append(responses, *resp)
		}
	}
	return responses, nil
}

func (u *userServiceImpl) QueryProfile(ctx context.Context, profileId uuid.UUID, unsigned bool, textureBaseUrl string) (*dto.CompleteProfileResponse, error) {
	user := model.User{}
	if err := u.db.First(&user, profileId).Error; err == nil {
		profile, err := user.Profile()
		if err != nil {
			return nil, err
		}
		response, err := profile.ToCompleteResponse(!unsigned, textureBaseUrl)
		if err != nil {
			return nil, err
		} else {
			return response, err
		}
	} else {
		// Use upstream service if configured (tasks.md T018)
		if u.upstreamService != nil {
			upstreamProfile, err := u.upstreamService.LookupProfile(ctx, util.UnsignedString(profileId), unsigned)
			if err != nil {
				return nil, sessionStorageError("Unable to query upstream profile. Try again.", err)
			}
			if upstreamProfile != nil {
				// UpstreamProfileResponse is now an alias of CompleteProfileResponse
				return upstreamProfile, nil
			}
		}
		// Degraded mode or profile not found
		return nil, util.YggdrasilError{Status: http.StatusNoContent}
	}
}

func (u *userServiceImpl) ProfileKey(accessToken string) (*ProfileKeyResponse, error) {
	token, ok := u.tokenService.GetToken(accessToken)
	if !ok || token.GetAvailableLevel() != model.Valid {
		err := util.NewForbiddenOperationError(util.MessageInvalidToken)
		err.Status = http.StatusUnauthorized
		return nil, err
	}
	resp := new(ProfileKeyResponse)
	now := time.Now().UTC()
	resp.RefreshedAfter = now
	resp.ExpiresAt = now.Add(90 * 24 * time.Hour)
	keyPair, err := u.getProfileKey(token.SelectedProfile.Id)
	if err != nil {
		return nil, err
	}
	resp.KeyPair = keyPair
	signStr := fmt.Sprintf("%d%s", resp.ExpiresAt.UnixMilli(), keyPair.PublicKey)
	sign, err := util.Sign(signStr)
	if err != nil {
		return nil, err
	}
	resp.PublicKeySignature = sign
	resp.PublicKeySignatureV2 = sign
	return resp, nil
}

func (u *userServiceImpl) SendEmail(email string, tokenType RegTokenType, ip string) error {
	if !u.regTokenService.IsSmtpEnabled() {
		return util.NewForbiddenOperationError("邮件服务未启用，请联系管理员")
	}
	if ip == "" {
		ip = "unknown"
	}
	if !u.allowEmail("ip:"+ip) || !u.allowEmail("email:"+email) {
		return util.YggdrasilError{
			Status:       http.StatusTooManyRequests,
			ErrorCode:    "ForbiddenOperationException",
			ErrorMessage: "Forbidden",
		}
	}
	var user model.User
	if err := u.db.Select("email", "password_reset_version").Where("email = ?", email).Take(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return util.NewForbiddenOperationError("user not found")
		}
		return util.NewIllegalArgumentError(err.Error())
	}
	return u.regTokenService.SendTokenEmail(tokenType, user.Email, user.PasswordResetVersion)
}

func (u *userServiceImpl) VerifyEmail(accessToken string) error {
	token, err := u.regTokenService.CheckToken(accessToken, RegisterToken)
	if err != nil {
		return err
	}

	user := model.User{}
	err = u.db.Where("email = ?", token.Email).First(&user).Error
	if err != nil {
		return util.NewIllegalArgumentError("user not found")
	}

	user.EmailVerified = true
	if err := u.db.Model(&user).Update("email_verified", user.EmailVerified).Error; err != nil {
		return err
	}
	_, _ = u.regTokenService.VerifyToken(accessToken, RegisterToken)
	return nil
}

func (u *userServiceImpl) ResetPassword(email string, password string, accessToken string) error {
	// Check if SMTP is enabled, if not return error
	if !u.regTokenService.IsSmtpEnabled() {
		return util.NewForbiddenOperationError("密码重置功能当前不可用，请联系管理员")
	}

	user := model.User{}
	err := u.db.Where("email = ?", email).First(&user).Error
	if err != nil {
		return util.NewIllegalArgumentError("user not found")
	}
	if len(password) < 6 {
		return util.NewIllegalArgumentError("bad format(password longer than 5)")
	}
	if len(password) > 72 { // bcrypt's maximum input length is in bytes.
		return util.NewIllegalArgumentError("bad format(password too long)")
	}
	token, err := u.regTokenService.CheckToken(accessToken, ResetPasswordToken)
	if err != nil {
		return err
	}
	if token.Email != user.Email {
		return util.NewIllegalArgumentError("email invalid")
	}
	if token.PasswordResetVersion != user.PasswordResetVersion {
		return util.NewIllegalArgumentError(util.MessageInvalidToken)
	}

	hashedPass, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	err = u.db.Transaction(func(tx *gorm.DB) error {
		updated := tx.Model(&user).Where("password_reset_version = ?", token.PasswordResetVersion).Updates(map[string]any{
			"email_verified":         true,
			"password":               string(hashedPass),
			"password_reset_version": gorm.Expr("password_reset_version + 1"),
		})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return util.NewIllegalArgumentError(util.MessageInvalidToken)
		}
		if err := u.tokenService.RemoveAll(user.ID); err != nil {
			return sessionStorageError("Unable to revoke sessions during password reset. Try again.", err)
		}
		_, err := u.regTokenService.CheckToken(accessToken, ResetPasswordToken)
		return err
	})
	if err != nil {
		return err
	}
	// The committed version invalidates every earlier link even if cache cleanup fails.
	_, _ = u.regTokenService.VerifyToken(accessToken, ResetPasswordToken)
	return nil
}

// allow looks up (or creates) a token-bucket limiter for the given cache key
// and consumes one token. Newly created limiters also consume their first
// token immediately, so the very first request is not given a "free pass"
// outside the configured burst budget.
func (u *userServiceImpl) allow(key string, rps rate.Limit, burst int) bool {
	if value, ok := u.limitLruCache.Get(key); ok {
		if limiter, ok := value.(*rate.Limiter); ok {
			return limiter.Allow()
		}
		u.limitLruCache.Remove(key)
	}
	// 冷键上的并发必须共用同一个 limiter：Get-miss 后各自 NewLimiter 再 Add，
	// 最后一次 Add 会覆盖掉前面那些已经被消耗过令牌的桶，于是 N 个并发请求
	// 各自拿到满桶，实际放行量远超配置的 burst（对 allowIP 而言就是一次冷启动
	// 能塞进远多于 10 次的 bcrypt 校验）。PeekOrAdd 在 LRU 自己的锁里完成
	// 「已存在就返回既有值，否则写入」，让创建这一步变成原子的。
	limiter := rate.NewLimiter(rps, burst)
	if previous, existed, _ := u.limitLruCache.PeekOrAdd(key, limiter); existed {
		if winner, ok := previous.(*rate.Limiter); ok {
			limiter = winner
		} else {
			// 键上存着非 limiter 的脏值，覆盖成我们的。
			u.limitLruCache.Add(key, limiter)
		}
	}
	return limiter.Allow()
}

func (u *userServiceImpl) allowUser(username string) bool {
	return u.allow("user:"+username, 0.2, 3)
}

// allowIP throttles login/signout attempts per-source-IP so that an attacker
// cannot bypass the per-username limiter by rotating usernames. The burst is
// generous enough to accommodate legitimate users behind shared NATs while
// still cutting off bcrypt-amplified credential-stuffing floods.
//
// 当 c.ClientIP() 因为反向代理 / TrustedProxies 配置异常返回空串时，
// 不再直接放行——那样攻击者只要让上游抹掉真实 IP 头就能整桶绕过限流。
// 改成回落到共用桶 "ip:unknown"，仍然受 0.5/10 的速率约束，对正常请求
// 影响极小，对滥用是一道兜底闸。
func (u *userServiceImpl) allowIP(ip string) bool {
	if ip == "" {
		ip = "unknown"
	}
	return u.allow("ip:"+ip, 0.5, 10)
}

func (u *userServiceImpl) allowEmail(key string) bool {
	// Prefix with "email_send:" so the email-send rate limiter never shares
	// a cache entry with the login limiters keyed on "ip:" / "user:". The
	// limiter is created lazily by the first caller, so a shared key would
	// freeze in whichever (rps, burst) ran first — typically the strict
	// email config (burst=1) — and lock out the next legitimate login from
	// the same IP.
	return u.allow("email_send:"+key, 0.02, 1)
}

func (u *userServiceImpl) getProfileKey(profileId uuid.UUID) (*ProfileKeyPair, error) {
	// Entries from the old namespace may have been returned without authentication.
	key := "authenticated:" + util.UnsignedString(profileId)
	if keyPair, ok := u.profileKeyCache.Get(key); ok {
		return keyPair, nil
	}
	if keyPair, ok := <-u.keyPairCh; ok {
		_ = u.profileKeyCache.Set(key, &keyPair, 0)
		return &keyPair, nil
	} else {
		return nil, errors.New("unable to generate rsa key pair")
	}
}

// genKeyPairRetryDelay is the back-off (in nanoseconds) applied between failed
// key generation attempts. Tests shorten it via setGenKeyPairHooksForTest.
var genKeyPairRetryDelay atomic.Int64

// generateOneKeyPairFn produces a single RSA key pair. It is swappable so tests
// can inject failures without touching the real crypto stack.
//
// 两者都用原子存取而不是裸变量：genKeyPair 的后台 goroutine 一旦启动就不会
// 退出，前一个测试留下的 goroutine 会在后一个测试改写这两个钩子的同时继续
// 读它们，裸变量在 go test -race 下必然被判成数据竞争（util.IsHostBlocked
// 之前踩过同一个坑，也是改成 atomic 解决的）。
var generateOneKeyPairFn atomic.Pointer[func() (ProfileKeyPair, error)]

func init() {
	genKeyPairRetryDelay.Store(int64(100 * time.Millisecond))
	var defaultFn func() (ProfileKeyPair, error) = generateOneKeyPair
	generateOneKeyPairFn.Store(&defaultFn)
}

// setGenKeyPairHooksForTest swaps the key pair generator and its retry delay,
// returning a func that restores both. Test-only helper; it lives here so the
// atomic access pattern stays in one place.
func setGenKeyPairHooksForTest(fn func() (ProfileKeyPair, error), delay time.Duration) (restore func()) {
	prevFn := generateOneKeyPairFn.Load()
	prevDelay := genKeyPairRetryDelay.Load()
	generateOneKeyPairFn.Store(&fn)
	genKeyPairRetryDelay.Store(int64(delay))
	return func() {
		generateOneKeyPairFn.Store(prevFn)
		genKeyPairRetryDelay.Store(prevDelay)
	}
}

// generateOneKeyPair generates a single RSA-2048 key pair encoded as PEM
// strings. Extracted from genKeyPair so the failure path is testable and so
// the goroutine loop can recover from transient errors without crashing the
// process.
func generateOneKeyPair() (ProfileKeyPair, error) {
	keyPair := ProfileKeyPair{}
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return keyPair, fmt.Errorf("rsa.GenerateKey: %w", err)
	}
	privateKeyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return keyPair, fmt.Errorf("MarshalPKCS8PrivateKey: %w", err)
	}
	keyPair.PrivateKey = string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: privateKeyBytes,
	}))
	publicKeyBytes, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		return keyPair, fmt.Errorf("MarshalPKIXPublicKey: %w", err)
	}
	keyPair.PublicKey = string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: publicKeyBytes,
	}))
	return keyPair, nil
}

func (u *userServiceImpl) genKeyPair() {
	for {
		// Recover per-iteration so a panic from generateOneKeyPair (or from the
		// channel send if that ever became panic-y) does NOT terminate the
		// goroutine. Function-level recover would catch the panic but then the
		// for-loop unwinds, the goroutine exits, the channel is never closed,
		// and every subsequent getProfileKey blocks forever on <-u.keyPairCh —
		// converting the original "crash the process" bug into a silent hang.
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("genKeyPair: recovered from panic: %v (retrying)", r)
					time.Sleep(time.Duration(genKeyPairRetryDelay.Load()))
				}
			}()
			keyPair, err := (*generateOneKeyPairFn.Load())()
			if err != nil {
				// Log and back off, then retry. RSA generation should essentially
				// never fail in practice; if it does we'd rather pause briefly
				// than crash the process or close the channel.
				log.Printf("genKeyPair: %v (retrying)", err)
				time.Sleep(time.Duration(genKeyPairRetryDelay.Load()))
				return
			}
			u.keyPairCh <- keyPair
		}()
	}
}

// mojangUsernameToUUID has been converted to a method to use upstreamService (tasks.md T018)
func (u *userServiceImpl) mojangUsernameToUUID(ctx context.Context, username string) (model.ProfileResponse, error) {
	response := model.ProfileResponse{}

	// Use upstream service if configured
	if u.upstreamService != nil {
		upstreamProfile, err := u.upstreamService.LookupByName(ctx, username)
		if err != nil {
			return response, err
		}
		if upstreamProfile != nil {
			response.Id = upstreamProfile.ID
			response.Name = upstreamProfile.Name
			return response, nil
		}
	}

	// Degraded mode: return empty response
	return response, util.YggdrasilError{Status: http.StatusNoContent}
}

// mojangUUIDToUUID has been converted to a method to use upstreamService (tasks.md T018)
func (u *userServiceImpl) mojangUUIDToUUID(ctx context.Context, uid string) (model.ProfileResponse, error) {
	response := model.ProfileResponse{}

	// Use upstream service if configured
	if u.upstreamService != nil {
		upstreamProfile, err := u.upstreamService.LookupByUUID(ctx, uid)
		if err != nil {
			return response, err
		}
		if upstreamProfile != nil {
			response.Id = upstreamProfile.ID
			response.Name = upstreamProfile.Name
			return response, nil
		}
	}

	// Degraded mode: return empty response
	return response, util.YggdrasilError{Status: http.StatusNoContent}
}

// mojangUsernamesToUUIDs has been converted to a method to use upstreamService (tasks.md T018)
func (u *userServiceImpl) mojangUsernamesToUUIDs(ctx context.Context, username []string) ([]*dto.ProfileResponse, error) {
	response := make([]*dto.ProfileResponse, 0)

	// Use upstream service if configured
	if u.upstreamService != nil {
		upstreamProfiles, err := u.upstreamService.LookupBulkProfiles(ctx, username)
		if err != nil {
			return response, err
		}
		if upstreamProfiles != nil {
			for _, upstreamProfile := range upstreamProfiles {
				response = append(response, upstreamProfile)
			}
			return response, nil
		}
	}

	// Degraded mode: return empty slice
	return response, nil
}
