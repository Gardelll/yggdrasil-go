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

package router

import (
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/dto"
	"yggdrasil-go/model"
	"yggdrasil-go/service"
)

func InitRouters(router *gin.Engine, db *gorm.DB, meta *dto.ServerMeta, smtpCfg *service.SmtpConfig, skinRootUrl string, upstreamService service.IUpstreamService, offlineUUID bool, cacheCfg *cache.Config) error {
	router.Use(cors.New(cors.Config{
		AllowAllOrigins:  true,
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "HEAD"},
		AllowHeaders:     []string{"Origin", "Content-Length", "Content-Type", "User-Agent", "Authorization"},
		ExposeHeaders:    []string{"Content-Length"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	}))

	tokenCache := cache.NewIndexedCache[*model.Token](cacheCfg, "token", 10000000)
	regTokenCache := cache.NewCache[model.RegToken](cacheCfg, "reg_token", 10000000)
	sessionCache := cache.NewCache[*model.AuthenticationSession](cacheCfg, "session", 100000)
	profileKeyCache := cache.NewCache[*dto.ProfileKeyPair](cacheCfg, "profile_key", 10000)

	tokenService := service.NewTokenService(tokenCache)
	regTokenService := service.NewRegTokenService(regTokenCache, smtpCfg)
	userService := service.NewUserService(tokenService, regTokenService, db, profileKeyCache, upstreamService, offlineUUID)
	sessionService := service.NewSessionService(sessionCache, tokenService, upstreamService)
	textureService := service.NewTextureService(tokenService, db)
	homeRouter, err := NewHomeRouter(meta, upstreamService)
	if err != nil {
		return err
	}
	userRouter := NewUserRouter(userService, skinRootUrl)
	sessionRouter := NewSessionRouter(sessionService, skinRootUrl)
	textureRouter := NewTextureRouter(textureService)

	router.GET("/", homeRouter.Home)
	router.HEAD("/", homeRouter.Home)
	router.GET("/yggdrasil", homeRouter.Home)
	authserver := router.Group("/authserver")
	{
		authserver.POST("/register", userRouter.Register)
		authserver.POST("/authenticate", userRouter.Login)
		authserver.POST("/change", userRouter.ChangeProfile)
		authserver.POST("/refresh", userRouter.Refresh)
		authserver.POST("/validate", userRouter.Validate)
		authserver.POST("/invalidate", userRouter.Invalidate)
		authserver.POST("/signout", userRouter.Signout)
		authserver.POST("/sendEmail", userRouter.SendEmail)
		authserver.POST("/verifyEmail", userRouter.VerifyEmail)
		authserver.POST("/resetPassword", userRouter.ResetPassword)
	}
	router.GET("/users/profiles/minecraft/:username", userRouter.UsernameToUUID)
	sessionserver := router.Group("/sessionserver/session/minecraft")
	{
		sessionserver.GET("/profile/:uuid", userRouter.QueryProfile)
		sessionserver.POST("/join", sessionRouter.JoinServer)
		sessionserver.GET("/hasJoined", sessionRouter.HasJoinedServer)
	}
	router.GET("/textures/:hash", textureRouter.GetTexture)
	api := router.Group("/api")
	{
		api.POST("/profiles/minecraft", userRouter.QueryUUIDs)
		api.POST("/user/profile/:uuid/:textureType", textureRouter.SetTexture)
		api.PUT("/user/profile/:uuid/:textureType", textureRouter.UploadTexture)
		api.DELETE("/user/profile/:uuid/:textureType", textureRouter.DeleteTexture)
		api.GET("/users/profiles/minecraft/:username", userRouter.UsernameToUUID)
	}
	minecraftservices := router.Group("/minecraftservices")
	{
		minecraftservices.GET("/player/attributes", userRouter.PlayerAttributes)
		minecraftservices.GET("/privacy/blocklist", userRouter.PlayerBlockList)
		minecraftservices.POST("/player/certificates", userRouter.ProfileKey)
		minecraftservices.GET("/publickeys", homeRouter.PublicKeys)
		minecraftservices.GET("/minecraft/profile/lookup/:uuid", userRouter.UUIDToUUID)
		minecraftservices.GET("/minecraft/profile/lookup/name/:username", userRouter.UsernameToUUID)
		minecraftservices.POST("/minecraft/profile/lookup/bulk/byname", userRouter.QueryUUIDs)
	}
	return nil
}
