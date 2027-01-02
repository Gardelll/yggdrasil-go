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
	"github.com/gin-gonic/gin"
	"net/http"
	"strings"
	"yggdrasil-go/dto"
	"yggdrasil-go/service"
	"yggdrasil-go/util"
)

type SessionRouter interface {
	JoinServer(c *gin.Context)
	HasJoinedServer(c *gin.Context)
}

type sessionRouterImpl struct {
	sessionService service.SessionService
	skinRootUrl    string
}

func NewSessionRouter(sessionService service.SessionService, skinRootUrl string) SessionRouter {
	sessionRouter := sessionRouterImpl{
		sessionService: sessionService,
		skinRootUrl:    skinRootUrl,
	}
	return &sessionRouter
}

func (s *sessionRouterImpl) JoinServer(c *gin.Context) {
	request := dto.JoinServerRequest{}
	err := c.ShouldBindJSON(&request)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusForbidden, util.NewForbiddenOperationError(err.Error()))
		return
	}
	ip := c.ClientIP()
	err = s.sessionService.JoinServer(c.Request.Context(), request.AccessToken, request.ServerId, request.SelectedProfile, ip)
	if err != nil {
		util.HandleError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func resolveTextureBaseURL(c *gin.Context, skinRootUrl string) string {
	if len(skinRootUrl) > 0 {
		return strings.TrimRight(skinRootUrl, "/") + "/textures"
	}
	scheme := "http"
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		candidate := strings.ToLower(strings.TrimSpace(strings.Split(proto, ",")[0]))
		if candidate == "http" || candidate == "https" {
			scheme = candidate
		} else if c.Request.TLS != nil {
			scheme = "https"
		}
	} else if c.Request.TLS != nil {
		scheme = "https"
	}
	host := c.Request.Host
	if host == "" {
		host = c.Request.URL.Host
	}
	return scheme + "://" + host + "/textures"
}

func (s *sessionRouterImpl) HasJoinedServer(c *gin.Context) {
	username := c.Query("username")
	serverId := c.Query("serverId")
	ip := c.Query("ip")
	textureBaseUrl := resolveTextureBaseURL(c, s.skinRootUrl)
	response, err := s.sessionService.HasJoinedServer(c.Request.Context(), serverId, username, ip, textureBaseUrl)
	if err != nil {
		util.HandleError(c, err)
		return
	}
	c.JSON(http.StatusOK, response)
}
