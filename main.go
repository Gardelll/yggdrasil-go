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

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/gin-gonic/gin"
	"gopkg.in/ini.v1"
	"gorm.io/gorm"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/router"
	"yggdrasil-go/service"
	"yggdrasil-go/util"
)

type MetaCfg struct {
	ServerName            string   `ini:"server_name"`
	ImplementationName    string   `ini:"implementation_name"`
	ImplementationVersion string   `ini:"implementation_version"`
	SkinDomains           []string `ini:"skin_domains"`
	SkinRootUrl           string   `ini:"skin_root_url"`
}

type ServerCfg struct {
	ServerAddress  string   `ini:"server_address"`
	TrustedProxies []string `ini:"trusted_proxies"`
	OfflineUUID    bool     `ini:"offline_uuid"`
}

type SmtpCfg struct {
	SmtpServer                string `ini:"smtp_server"`
	SmtpPort                  int    `ini:"smtp_port"`
	SmtpSsl                   bool   `ini:"smtp_ssl"`
	EmailFrom                 string `ini:"email_from"`
	SmtpUser                  string `ini:"smtp_user"`
	SmtpPassword              string `ini:"smtp_password"`
	Proxy                     string `ini:"proxy"`
	TitlePrefix               string `ini:"title_prefix"`
	RegisterTemplateFile      string `ini:"register_template_file"`
	RegisterTemplate          string `ini:"register_template"`
	ResetPasswordTemplateFile string `ini:"reset_password_template_file"`
	ResetPasswordTemplate     string `ini:"reset_password_template"`
}

// IsSmtpConfigValid checks if SMTP configuration is valid based on required fields
func IsSmtpConfigValid(cfg *SmtpCfg) bool {
	return cfg.SmtpServer != "" && cfg.SmtpPort > 0
}

// handleListenErr 判断 HTTP server ListenAndServe 返回的错误是否为致命错误。
// 返回 nil 表示这是 graceful shutdown 引起的正常关闭 (http.ErrServerClosed)，
// 返回非 nil 表示真实的监听错误（例如端口被占），调用方应让进程退出。
func handleListenErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	configFilePath := "config.ini"
	cfg, err := ini.LooseLoad(configFilePath)
	if err != nil {
		log.Fatal("无法读取配置文件", err)
	}
	meta := MetaCfg{
		ServerName:            "A Mojang Yggdrasil Server",
		ImplementationName:    "go-yggdrasil-server",
		ImplementationVersion: "v0.0.1",
		SkinDomains:           []string{".example.com", "localhost"},
		SkinRootUrl:           "http://localhost:8080",
	}
	err = cfg.Section("meta").MapTo(&meta)
	if err != nil {
		log.Fatal("无法读取配置文件", err)
	}
	dbCfg := util.DbCfg{
		DatabaseDriver: "sqlite",
		DatabaseDsn:    "file:sqlite.db?_journal_mode=WAL&_busy_timeout=5000",
	}
	err = cfg.Section("database").MapTo(&dbCfg)
	if err != nil {
		log.Fatal("无法读取配置文件", err)
	}
	pathSection := cfg.Section("paths")
	privateKeyPath := pathSection.Key("private_key_file").MustString("private.pem")
	publicKeyPath := pathSection.Key("public_key_file").MustString("public.pem")
	serverCfg := ServerCfg{
		ServerAddress: ":8080",
		TrustedProxies: []string{
			"127.0.0.0/8",
			"10.0.0.0/8",
			"192.168.0.0/16",
			"172.16.0.0/12",
		},
	}
	err = cfg.Section("server").MapTo(&serverCfg)
	if err != nil {
		log.Fatal("无法读取配置文件", err)
	}
	smtpCfg := SmtpCfg{
		SmtpServer:            "",
		SmtpPort:              0,
		SmtpSsl:               false,
		EmailFrom:             "Go Yggdrasil Server <mc@example.com>",
		TitlePrefix:           "[A Mojang Yggdrasil Server]",
		RegisterTemplate:      "请访问下面的链接进行验证: <pre>" + meta.SkinRootUrl + "/profile/#emailVerifyToken={{.AccessToken}}</pre>",
		ResetPasswordTemplate: "请访问下面的链接进行密码重置: <pre>" + meta.SkinRootUrl + "/profile/resetPassword#passwordResetToken={{.AccessToken}}</pre>",
	}
	err = cfg.Section("smtp").MapTo(&smtpCfg)
	if err != nil {
		log.Fatal("无法读取 SMTP 配置文件", err)
	}

	// Default upstream configuration (Mojang official)
	upstreamCfg := util.UpstreamConfig{
		PoolSize:        100,
		RetryInterval:   100,
		RecoveryTimeout: 600000,
	}
	upstreamSection, err := cfg.GetSection("upstream")
	if upstreamSection != nil {
		if err = upstreamSection.MapTo(&upstreamCfg); err != nil {
			log.Fatal("无法读取上游配置文件", err)
		}
	}

	_, err = os.Stat(configFilePath)
	if err != nil && os.IsNotExist(err) {
		log.Println("配置文件不存在，已使用默认配置")

		upstreamCfg.Services = []string{"mojang"}
		upstreamMojangCfg := util.UpstreamServiceConfig{
			Id:              "mojang",
			ProfileURL:      util.DefaultMojangProfileURL,
			LookupByNameURL: util.DefaultMojangLookupByNameURL,
			LookupByUUIDURL: util.DefaultMojangLookupByUUIDURL,
			BulkLookupURL:   util.DefaultMojangBulkLookupURL,
			HasJoinedURL:    util.DefaultMojangHasJoinedURL,
			PublicKeysURL:   util.DefaultMojangPublicKeysURL,
			Timeout:         util.DefaultMojangTimeout,
		}

		_ = cfg.Section("meta").ReflectFrom(&meta)
		_ = cfg.Section("database").ReflectFrom(&dbCfg)
		_ = cfg.Section("server").ReflectFrom(&serverCfg)
		_ = cfg.Section("smtp").ReflectFrom(&smtpCfg)
		_ = cfg.Section("upstream").ReflectFrom(&upstreamCfg)
		_ = cfg.Section("upstream_mojang").ReflectFrom(&upstreamMojangCfg)

		err = cfg.SaveToIndent(configFilePath, " ")
		if err != nil {
			log.Println("警告: 无法保存配置文件", err)
		}
	}
	// Check SMTP configuration validity and log status
	smtpEnabled := IsSmtpConfigValid(&smtpCfg)
	if smtpEnabled {
		log.Println("SMTP 配置正确, 邮箱验证已启用")
	} else {
		log.Println("SMTP 配置缺失, 已禁用邮箱验证")
	}

	// 发信代理：[smtp] proxy 优先，留空时回退到 SMTP_PROXY / ALL_PROXY 环境变量。
	// 无效值 fail-fast，避免运营方以为邮件走了代理、实际上却在直连（或压根发不出去）；
	// 只在邮件功能启用时才校验，免得没配邮件的部署被一个用不上的代理变量拦在启动之前。
	var smtpProxy string
	if smtpEnabled {
		resolved, source, proxyErr := util.ResolveProxyWithEnv(smtpCfg.Proxy, util.SMTPProxyEnvVars)
		if proxyErr != nil {
			if source == util.ProxySourceConfig {
				log.Fatalf("错误: [smtp] proxy 配置无效: %v", proxyErr)
			}
			log.Fatalf("错误: 环境变量 %s 的代理地址无效: %v", source, proxyErr)
		}
		smtpProxy = resolved
		if smtpProxy != "" {
			if source == util.ProxySourceConfig {
				log.Printf("SMTP 发信将通过代理: %s", util.RedactProxyForLog(smtpProxy))
			} else {
				log.Printf("SMTP 发信将通过代理 %s (继承自环境变量 %s, 如需直连请设置 [smtp] proxy = %s)",
					util.RedactProxyForLog(smtpProxy), source, util.ProxyDirectKeyword)
			}
		}
	}
	if err := checkRsaKeyFile(privateKeyPath, publicKeyPath); err != nil {
		log.Fatalln("RSA 密钥文件检查失败:", err)
	}
	publicKeyContent, err := os.ReadFile(publicKeyPath)
	if err != nil {
		log.Fatal("无法读取公钥内容", err)
	}
	db, err := gorm.Open(util.GetDialector(dbCfg), &gorm.Config{
		SkipDefaultTransaction: true,
	})
	if err != nil {
		log.Fatal("无法连接数据库", err)
	}
	configureDatabasePool(db)
	err = db.AutoMigrate(&model.User{}, &model.Texture{})
	if err != nil {
		log.Fatal("无法导入数据库", err)
	}
	serverMeta := dto.ServerMeta{}
	serverMeta.Meta.ServerName = meta.ServerName
	serverMeta.Meta.ImplementationName = meta.ImplementationName
	serverMeta.Meta.ImplementationVersion = meta.ImplementationVersion
	serverMeta.Meta.FeatureNoMojangNamespace = true
	serverMeta.Meta.FeatureEnableProfileKey = true
	serverMeta.Meta.FeatureEnableMojangAntiFeatures = true
	serverMeta.Meta.Links.Homepage = meta.SkinRootUrl + "/profile/"
	serverMeta.Meta.Links.Register = meta.SkinRootUrl + "/profile/"
	serverMeta.SkinDomains = meta.SkinDomains
	serverMeta.SignaturePublickey = string(publicKeyContent)
	r := gin.Default()
	err = r.SetTrustedProxies(serverCfg.TrustedProxies)
	if err != nil {
		log.Fatal(err)
	}
	// 优先使用文件模板，如果文件路径配置了的话
	registerTemplate := smtpCfg.RegisterTemplate
	if smtpCfg.RegisterTemplateFile != "" {
		if content, err := os.ReadFile(smtpCfg.RegisterTemplateFile); err == nil {
			registerTemplate = string(content)
		}
	}

	resetPasswordTemplate := smtpCfg.ResetPasswordTemplate
	if smtpCfg.ResetPasswordTemplateFile != "" {
		if content, err := os.ReadFile(smtpCfg.ResetPasswordTemplateFile); err == nil {
			resetPasswordTemplate = string(content)
		}
	}

	smtpConfig := service.SmtpConfig{
		Enabled:               smtpEnabled,
		SmtpServer:            smtpCfg.SmtpServer,
		SmtpPort:              smtpCfg.SmtpPort,
		SmtpSsl:               smtpCfg.SmtpSsl,
		EmailFrom:             smtpCfg.EmailFrom,
		SmtpUser:              smtpCfg.SmtpUser,
		SmtpPassword:          smtpCfg.SmtpPassword,
		Proxy:                 smtpProxy,
		TitlePrefix:           smtpCfg.TitlePrefix,
		RegisterTemplate:      registerTemplate,
		ResetPasswordTemplate: resetPasswordTemplate,
		ServerName:            meta.ServerName,
		SkinRootUrl:           meta.SkinRootUrl,
	}

	// Initialize upstream service
	// Behavior:
	// - No [upstream] section: Default Mojang upstream (backward compatibility)
	// - [upstream] section with empty services: Pure local mode (no upstreams)
	// - [upstream] section with services: Configured upstreams
	upstreamServiceConfigs, err := util.ParseUpstreamConfig(&upstreamCfg, cfg)
	if err != nil {
		log.Fatalf("错误: 无法解析上游服务配置: %v", err)
	}

	var upstreamService service.IUpstreamService
	if len(upstreamServiceConfigs) > 0 {
		upstreamService, err = service.NewUpstreamService(&upstreamCfg, upstreamServiceConfigs)

		if err != nil {
			log.Fatalf("错误: 无法初始化上游服务: %v", err)
		}

		// Check if using default Mojang upstream
		if upstreamSection == nil {
			log.Printf("上游认证服务已初始化 (默认 Mojang 上游，向后兼容模式)")
		} else {
			log.Printf("上游认证服务已初始化 (启用服务: %s)", strings.Join(upstreamCfg.Services, ", "))
		}
	} else {
		log.Println("上游认证服务已禁用 (纯本地模式)")
		upstreamService = nil
	}

	if serverCfg.OfflineUUID {
		log.Println("已启用离线 UUID 兼容模式")
	}
	cacheCfg := cache.Config{
		Driver:        "memory",
		RedisMode:     "standalone",
		RedisAddress:  "127.0.0.1:6379",
		RedisPassword: "",
		RedisDB:       0,
		RedisPrefix:   "ygg:",
	}
	_ = cfg.Section("cache").MapTo(&cacheCfg)
	log.Printf("缓存驱动: %s", cacheCfg.Driver)
	if err := router.InitRouters(r, db, &serverMeta, &smtpConfig, meta.SkinRootUrl, upstreamService, serverCfg.OfflineUUID, &cacheCfg); err != nil {
		log.Fatalln("无法初始化路由:", err)
	}
	r.Static("/profile", "assets")
	r.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/profile/") {
			c.File("assets/index.html")
		}
	})
	srv := &http.Server{
		Addr:    serverCfg.ServerAddress,
		Handler: r,
	}
	go func() {
		if err := handleListenErr(srv.ListenAndServe()); err != nil {
			log.Fatalf("listen: %s", err)
		}
	}()
	log.Printf("已启动, 地址: %s\n", srv.Addr)
	// 缓冲必须 >= 1：runtime 投递信号用的是非阻塞发送，无缓冲 channel 上只有
	// 「此刻已有接收者 park 住」才送得进去。Notify 返回到下面 <-quit 真正 park
	// 之间的那个窗口里到达的信号会被直接丢弃，而 Notify 又已经摘掉了默认的
	// 终止行为 —— 表现为「刚起来就 docker stop / Ctrl-C 时进程毫无反应」，
	// 优雅关闭没跑，只能等宽限期结束被 SIGKILL 硬切。
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("关闭...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatal("强制关闭:", err)
	}
	log.Println("退出")
}

func configureDatabasePool(db *gorm.DB) {
	if db.Dialector.Name() != "sqlite" {
		return
	}
	// SQLite 写锁是库级的；结合 withLockedSessionUser 的写事务锁，
	// 即使旧配置仍使用 cache=shared，限制单连接并启用 busy_timeout 也能避免
	// 并发登录/刷新/重置密码时立即报 SQLITE_LOCKED (503)。
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	_ = db.Exec("PRAGMA busy_timeout = 5000").Error
}

// checkRsaKeyFile 确保 RSA 私钥/公钥文件存在并加载到 util.PrivateKey。
// 若私钥文件不存在则生成新的密钥对；若已存在则解析它。
// 返回 error 而非 log.Fatal，以便上层在测试或正常运行时统一处理。
func checkRsaKeyFile(privateKeyPath string, publicKeyPath string) error {
	_, err := os.Stat(privateKeyPath)
	if err != nil && os.IsNotExist(err) {
		privatePem, err := os.OpenFile(privateKeyPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
		if err != nil {
			return fmt.Errorf("无法创建私钥文件: %w", err)
		}
		defer privatePem.Close()
		publicPem, err := os.OpenFile(publicKeyPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return fmt.Errorf("无法创建公钥文件: %w", err)
		}
		defer publicPem.Close()
		privateKey, err := rsa.GenerateKey(rand.Reader, 4096)
		if err != nil {
			return fmt.Errorf("无法生成 RSA 密钥: %w", err)
		}
		util.PrivateKey = privateKey
		privateKeyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
		if err != nil {
			return fmt.Errorf("无法序列化 RSA 密钥: %w", err)
		}
		err = pem.Encode(privatePem, &pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: privateKeyBytes,
		})
		if err != nil {
			return fmt.Errorf("无法写入私钥文件: %w", err)
		}
		publicKeyBytes, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
		if err != nil {
			return fmt.Errorf("无法序列化 RSA 公钥: %w", err)
		}
		err = pem.Encode(publicPem, &pem.Block{
			Type:  "PUBLIC KEY",
			Bytes: publicKeyBytes,
		})
		if err != nil {
			return fmt.Errorf("无法写入公钥文件: %w", err)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("无法打开私钥文件: %w", err)
	}
	pemContent, err := os.ReadFile(privateKeyPath)
	if err != nil {
		return fmt.Errorf("无法读取私钥文件: %w", err)
	}
	pemBlock, _ := pem.Decode(pemContent)
	if pemBlock == nil {
		return fmt.Errorf("私钥文件 %s 不是有效的 PEM 格式", privateKeyPath)
	}
	privateKeyI, err := x509.ParsePKCS8PrivateKey(pemBlock.Bytes)
	if err != nil {
		return fmt.Errorf("无法解析私钥文件: %w", err)
	}
	rsaKey, ok := privateKeyI.(*rsa.PrivateKey)
	if !ok {
		return fmt.Errorf("私钥文件 %s 不是 RSA 私钥", privateKeyPath)
	}
	util.PrivateKey = rsaKey
	return nil
}
