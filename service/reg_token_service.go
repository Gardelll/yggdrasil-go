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
	"crypto/tls"
	"fmt"
	"github.com/wneessen/go-mail"
	"net"
	"regexp"
	"text/template"
	"yggdrasil-go/cache"
	"yggdrasil-go/model"
	"yggdrasil-go/util"
)

// regTokenTTL 直接引用 model.RegTokenTTL 作为单一来源——之前在这里硬编码
// 10*time.Minute、IsValid 里又硬编码一份，任何一边偷偷改了都会让两边静默
// 漂移（缓存已驱逐但 IsValid 仍说有效 / 反过来）。
const regTokenTTL = model.RegTokenTTL

type RegTokenService interface {
	SendTokenEmail(tokenType RegTokenType, email string, passwordResetVersion uint64) error
	CheckToken(accessToken string, expected RegTokenType) (model.RegToken, error)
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
	Enabled      bool
	SmtpServer   string
	SmtpPort     int
	SmtpSsl      bool
	EmailFrom    string
	SmtpUser     string
	SmtpPassword string
	// Proxy 是发信要经过的代理 URL（"" 表示直连）。由 main 解析 [smtp] proxy
	// 与 SMTP_PROXY / ALL_PROXY 环境变量后填入，这里拿到的已是最终生效值。
	// 支持 http / https（CONNECT 隧道）与 socks5。
	Proxy                 string
	TitlePrefix           string
	RegisterTemplate      string
	ResetPasswordTemplate string
	// ServerName 与 SkinRootUrl 透传到模板渲染上下文，使运营方可以在邮件
	// 文案中写 {{.ServerName}} / {{.SkinRootUrl}}（templates/email_*.html
	// 就是这么用的）。修复前模板只能拿到 model.RegToken 的字段，渲染会
	// 在 Execute 阶段以 "can't evaluate field ServerName in type
	// model.RegToken" 失败，而 Register 又会把这个错误静默丢掉。
	ServerName  string
	SkinRootUrl string
}

// emailTemplateData 是 RegisterTemplate / ResetPasswordTemplate 的渲染上下文。
// 字段名故意与既有 templates/email_*.html 中的 {{.AccessToken}} /
// {{.Email}} / {{.ServerName}} / {{.SkinRootUrl}} 保持一致，新增字段时请
// 同步更新 docs 与默认模板，以免运营方误用未注入的字段而被静默截断。
//
// CreatedAt / Type 是为了向下兼容：早期版本的渲染上下文是裸的 model.RegToken，
// 运营方的自定义模板里可能引用了 {{.CreatedAt}}（有效期文案）或 {{.Type}}。
// 升级后若把字段去掉，template.Execute 会以 "can't evaluate field" 失败，
// SendTokenEmail 把错误回传到 Register/SendEmail 入口，HTTP 端点立即 500。
// 这里继续暴露这两个字段，让现存模板不至于被破坏。
type emailTemplateData struct {
	AccessToken string
	Email       string
	CreatedAt   int64
	Type        uint
	ServerName  string
	SkinRootUrl string
}

type regTokenServiceImpl struct {
	tokenCache            cache.Cache[model.RegToken]
	smtpEnabled           bool
	smtpServer            string
	smtpPort              int
	smtpSsl               bool
	smtpUser              string
	smtpPassword          string
	smtpProxy             string
	emailFrom             string
	titlePrefix           string
	serverName            string
	skinRootUrl           string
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
		smtpProxy:             smtpCfg.Proxy,
		emailFrom:             smtpCfg.EmailFrom,
		titlePrefix:           smtpCfg.TitlePrefix,
		serverName:            smtpCfg.ServerName,
		skinRootUrl:           smtpCfg.SkinRootUrl,
		registerTemplate:      template.Must(template.New("register").Parse(registerTemplate)),
		resetPasswordTemplate: template.Must(template.New("resetPassword").Parse(resetPasswordTemplate)),
	}
	return &impl
}

func (r *regTokenServiceImpl) SendTokenEmail(tokenType RegTokenType, email string, passwordResetVersion uint64) error {
	return r.sendTokenEmail(context.Background(), tokenType, email, passwordResetVersion)
}

func (r *regTokenServiceImpl) sendTokenEmail(ctx context.Context, tokenType RegTokenType, email string, passwordResetVersion uint64) error {
	// If SMTP is not enabled, return immediately without sending email
	if !r.smtpEnabled {
		return nil
	}

	token := model.NewRegToken(email)
	token.Type = uint(tokenType)
	if tokenType == ResetPasswordToken {
		token.PasswordResetVersion = passwordResetVersion
	}

	data := emailTemplateData{
		AccessToken: token.AccessToken,
		Email:       token.Email,
		CreatedAt:   token.CreatedAt,
		Type:        token.Type,
		ServerName:  r.serverName,
		SkinRootUrl: r.skinRootUrl,
	}

	var subject, body string
	buf := bytes.Buffer{}
	switch tokenType {
	case RegisterToken:
		subject = fmt.Sprintf("%s 注册验证码", r.titlePrefix)
		if err := r.registerTemplate.Execute(&buf, data); err != nil {
			return fmt.Errorf("execute registerTemplate error: %v", err)
		}
		body = buf.String()
	case ResetPasswordToken:
		subject = fmt.Sprintf("%s 重置密码验证码", r.titlePrefix)
		if err := r.resetPasswordTemplate.Execute(&buf, data); err != nil {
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

	// 走代理时用自定义 DialContextFunc 把 TCP 隧道接进来。注意 go-mail 一旦
	// 看到自定义 dialer 就不再套它自己的 tls.Dialer，所以 smtp_ssl=true
	// （隐式 TLS / 465）必须由我们在隧道之上补完 TLS 握手，否则会拿明文连接
	// 去撞 SMTPS 端口，表现为握手超时或 EOF。STARTTLS（smtp_ssl=false）不受
	// 影响：那是 go-mail 在连接建立之后自己升级的。
	if r.smtpProxy != "" {
		var tlsConfig *tls.Config
		if r.smtpSsl {
			tlsConfig = &tls.Config{ServerName: r.smtpServer, MinVersion: tls.VersionTLS12}
		}
		dialContext, err := util.BuildProxyDialContext(r.smtpProxy, tlsConfig)
		if err != nil {
			return fmt.Errorf("failed to build smtp proxy dialer: %s", err)
		}
		var proxyConn net.Conn
		defer func() {
			if proxyConn != nil {
				_ = proxyConn.Close()
			}
		}()
		opts = append(opts, mail.WithDialContextFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			proxyConn = conn
			// go-mail's dial context has a deadline, but it reads the greeting
			// and performs EHLO/TLS/AUTH on the socket before setting its own.
			if deadline, ok := ctx.Deadline(); ok {
				if err := conn.SetDeadline(deadline); err != nil {
					return nil, err
				}
			}
			return conn, nil
		}))
	}

	client, err := mail.NewClient(r.smtpServer, opts...)
	if err != nil {
		return fmt.Errorf("failed to create mail client: %s", err)
	}
	if r.smtpSsl {
		client.SetSSL(true)
	}
	if err := r.tokenCache.Set(token.AccessToken, token, regTokenTTL); err != nil {
		return fmt.Errorf("failed to store email token: %w", err)
	}
	if err := client.DialAndSendWithContext(ctx, message); err != nil {
		return fmt.Errorf("failed to send mail: %w", err)
	}
	return nil
}

func (r *regTokenServiceImpl) CheckToken(accessToken string, expected RegTokenType) (model.RegToken, error) {
	regToken, ok := r.tokenCache.Get(accessToken)
	if !ok {
		return model.RegToken{}, util.NewIllegalArgumentError(util.MessageInvalidToken)
	}

	if !regToken.IsValid() {
		return model.RegToken{}, util.NewIllegalArgumentError("wrong access token or email")
	}

	// 校验令牌用途与调用方期望一致；不匹配时拒绝且**不**消费令牌，
	// 这样攻击者无法用一个误投递的 register token 把合法用户的 reset
	// 流程也一并废掉。
	if RegTokenType(regToken.Type) != expected {
		return model.RegToken{}, util.NewIllegalArgumentError(util.MessageInvalidToken)
	}
	return regToken, nil
}

func (r *regTokenServiceImpl) VerifyToken(accessToken string, expected RegTokenType) (string, error) {
	token, err := r.CheckToken(accessToken, expected)
	if err != nil {
		return "", err
	}
	// The immutable token is consumed only by the caller whose deletion succeeds.
	if !r.tokenCache.Remove(accessToken) {
		return "", util.NewIllegalArgumentError(util.MessageInvalidToken)
	}
	return token.Email, nil
}

func (r *regTokenServiceImpl) IsSmtpEnabled() bool {
	return r.smtpEnabled
}
