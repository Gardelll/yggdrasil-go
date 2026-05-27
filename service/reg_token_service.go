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
	"fmt"
	"github.com/wneessen/go-mail"
	"regexp"
	"text/template"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/model"
	"yggdrasil-go/util"
)

// regTokenTTL 与 model.RegToken.IsValid 中的过期窗口保持一致，
// 防止缓存条目无 TTL 永久驻留导致 Redis 键空间无界增长 / Memory LRU 被过期 entry 占满。
const regTokenTTL = 10 * time.Minute

type RegTokenService interface {
	SendTokenEmail(tokenType RegTokenType, email string) error
	// VerifyToken 校验访问令牌是否存在、未过期，且其用途（type）与调用方
	// 期望的 expected 一致；一致才会从缓存中移除并返回令牌绑定的邮箱。
	// expected 用于阻止 register/reset 令牌被混用。
	VerifyToken(accessToken string, expected RegTokenType) (string, error)
	IsSmtpEnabled() bool
}

type RegTokenType uint

const (
	RegisterToken RegTokenType = iota
	ResetPasswordToken
)

type SmtpConfig struct {
	Enabled               bool
	SmtpServer            string
	SmtpPort              int
	SmtpSsl               bool
	EmailFrom             string
	SmtpUser              string
	SmtpPassword          string
	TitlePrefix           string
	RegisterTemplate      string
	ResetPasswordTemplate string
}

type regTokenServiceImpl struct {
	tokenCache            cache.Cache[model.RegToken]
	smtpEnabled           bool
	smtpServer            string
	smtpPort              int
	smtpSsl               bool
	smtpUser              string
	smtpPassword          string
	emailFrom             string
	titlePrefix           string
	registerTemplate      *template.Template
	resetPasswordTemplate *template.Template
}

// removeHtmlComments removes HTML comments from a string using regex
// This matches <!-- ... --> patterns including multiline comments
func removeHtmlComments(htmlContent string) string {
	// Regex pattern to match HTML comments: <!-- ... -->
	// The (?s) flag makes . match newlines as well
	commentRegex := regexp.MustCompile(`(?s)<!--.*?-->`)
	return commentRegex.ReplaceAllString(htmlContent, "")
}

func NewRegTokenService(tokenCache cache.Cache[model.RegToken], smtpCfg *SmtpConfig) RegTokenService {
	// Remove HTML comments from templates
	registerTemplate := removeHtmlComments(smtpCfg.RegisterTemplate)
	resetPasswordTemplate := removeHtmlComments(smtpCfg.ResetPasswordTemplate)

	impl := regTokenServiceImpl{
		tokenCache:            tokenCache,
		smtpEnabled:           smtpCfg.Enabled,
		smtpServer:            smtpCfg.SmtpServer,
		smtpPort:              smtpCfg.SmtpPort,
		smtpSsl:               smtpCfg.SmtpSsl,
		smtpUser:              smtpCfg.SmtpUser,
		smtpPassword:          smtpCfg.SmtpPassword,
		emailFrom:             smtpCfg.EmailFrom,
		titlePrefix:           smtpCfg.TitlePrefix,
		registerTemplate:      template.Must(template.New("register").Parse(registerTemplate)),
		resetPasswordTemplate: template.Must(template.New("resetPassword").Parse(resetPasswordTemplate)),
	}
	return &impl
}

func (r *regTokenServiceImpl) SendTokenEmail(tokenType RegTokenType, email string) error {
	// If SMTP is not enabled, return immediately without sending email
	if !r.smtpEnabled {
		return nil
	}

	token := model.NewRegToken(email)
	token.Type = uint(tokenType)
	_ = r.tokenCache.Set(token.AccessToken, token, regTokenTTL)

	var subject, body string
	buf := bytes.Buffer{}
	switch tokenType {
	case RegisterToken:
		subject = fmt.Sprintf("%s 注册验证码", r.titlePrefix)
		if err := r.registerTemplate.Execute(&buf, token); err != nil {
			return fmt.Errorf("execute registerTemplate error: %v", err)
		}
		body = buf.String()
	case ResetPasswordToken:
		subject = fmt.Sprintf("%s 重置密码验证码", r.titlePrefix)
		if err := r.resetPasswordTemplate.Execute(&buf, token); err != nil {
			return fmt.Errorf("execute resetPasswordTemplate error: %v", err)
		}
		body = buf.String()
	default:
		return fmt.Errorf("unknown token type")
	}

	message := mail.NewMsg()
	if err := message.From(r.emailFrom); err != nil {
		return fmt.Errorf("failed to set From address: %s", err)
	}
	if err := message.To(email); err != nil {
		return fmt.Errorf("failed to set To address: %s", err)
	}
	message.Subject(subject)
	message.SetBodyString(mail.TypeTextHTML, body)

	// 根据是否配置了凭据来决定 AUTH / TLS 策略：
	//   - 有凭据 ⇒ 启用 SMTPAuthPlain，并保留 go-mail 默认的 TLSMandatory，
	//     这样在网络上发送的口令永远受 STARTTLS（或显式 SSL）保护；
	//   - 无凭据 ⇒ 不启用 AUTH，TLS 放宽为 Opportunistic：在面向纯文本本地
	//     中继 / 内网 mailpit 等场景里能正常投递，且没有口令需要保护。
	// 修复前两者都被强制启用，造成只要服务器没通告 AUTH 或 STARTTLS，
	// 邮件就永远发不出去 —— Register 又会静默吞掉这个错误，把用户卡在
	// EmailVerified=false。
	opts := []mail.Option{mail.WithPort(r.smtpPort)}
	if r.smtpUser != "" || r.smtpPassword != "" {
		opts = append(opts,
			mail.WithSMTPAuth(mail.SMTPAuthPlain),
			mail.WithUsername(r.smtpUser),
			mail.WithPassword(r.smtpPassword),
		)
	} else {
		opts = append(opts, mail.WithTLSPolicy(mail.TLSOpportunistic))
	}
	client, err := mail.NewClient(r.smtpServer, opts...)
	if err != nil {
		return fmt.Errorf("failed to create mail client: %s", err)
	}
	if r.smtpSsl {
		client.SetSSL(true)
	}
	if err := client.DialAndSend(message); err != nil {
		return fmt.Errorf("failed to send mail: %s", err)
	}
	return nil
}

func (r *regTokenServiceImpl) VerifyToken(accessToken string, expected RegTokenType) (string, error) {
	regToken, ok := r.tokenCache.Get(accessToken)
	if !ok {
		return "", util.NewIllegalArgumentError(util.MessageInvalidToken)
	}

	if !regToken.IsValid() {
		return "", util.NewIllegalArgumentError("wrong access token or email")
	}

	// 校验令牌用途与调用方期望一致；不匹配时拒绝且**不**消费令牌，
	// 这样攻击者无法用一个误投递的 register token 把合法用户的 reset
	// 流程也一并废掉。
	if RegTokenType(regToken.Type) != expected {
		return "", util.NewIllegalArgumentError(util.MessageInvalidToken)
	}

	r.tokenCache.Remove(accessToken)
	return regToken.Email, nil
}

func (r *regTokenServiceImpl) IsSmtpEnabled() bool {
	return r.smtpEnabled
}
