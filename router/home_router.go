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
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"yggdrasil-go/dto"
	"yggdrasil-go/service"
)

// publicKeysCacheTTL bounds how long a cached PublicKeys response is reused
// before the handler refreshes it from upstream. This lets the server pick up
// upstream key rotations / recoveries without a restart.
const publicKeysCacheTTL = 5 * time.Minute

type HomeRouter interface {
	Home(c *gin.Context)
	PublicKeys(c *gin.Context)
}

type homeRouterImpl struct {
	serverMeta      dto.ServerMeta
	myPubKey        dto.KeyPair
	upstreamService service.IUpstreamService // Upstream authentication service (optional)

	// cacheMu guards cachedPubKey / cachedAt. Concurrent /publickeys requests
	// would otherwise race on these fields.
	cacheMu      sync.RWMutex
	cachedPubKey *dto.PublicKeys
	cachedAt     time.Time
}

// NewHomeRouter 构造首页路由实现。若 meta.SignaturePublickey 不是有效 PEM，
// 返回 error 而非在解码 nil 上触发 panic。
func NewHomeRouter(meta *dto.ServerMeta, upstreamService service.IUpstreamService) (HomeRouter, error) {
	signaturePubKey, _ := pem.Decode([]byte(meta.SignaturePublickey))
	if signaturePubKey == nil {
		return nil, fmt.Errorf("meta.SignaturePublickey 不是有效的 PEM 格式")
	}
	homeRouter := homeRouterImpl{
		serverMeta:      *meta,
		myPubKey:        dto.KeyPair{PublicKey: base64.StdEncoding.EncodeToString(signaturePubKey.Bytes)},
		upstreamService: upstreamService,
	}
	return &homeRouter, nil
}

// Home 首页路由
func (h *homeRouterImpl) Home(c *gin.Context) {
	c.JSON(http.StatusOK, h.serverMeta)
}

// loadCached returns the cached PublicKeys if it exists and is still fresh.
func (h *homeRouterImpl) loadCached() *dto.PublicKeys {
	h.cacheMu.RLock()
	defer h.cacheMu.RUnlock()
	if h.cachedPubKey == nil {
		return nil
	}
	if time.Since(h.cachedAt) > publicKeysCacheTTL {
		return nil
	}
	return h.cachedPubKey
}

// storeCached records a fresh PublicKeys snapshot. Callers MUST only invoke
// this with a result they consider authoritative (upstream success, or no
// upstream configured) — never with a degraded "local key only" fallback that
// was produced because upstream failed transiently.
func (h *homeRouterImpl) storeCached(pk *dto.PublicKeys) {
	h.cacheMu.Lock()
	h.cachedPubKey = pk
	h.cachedAt = time.Now()
	h.cacheMu.Unlock()
}

func (h *homeRouterImpl) PublicKeys(c *gin.Context) {
	if cached := h.loadCached(); cached != nil {
		c.JSON(http.StatusOK, cached)
		return
	}

	publicKeys := dto.PublicKeys{}
	upstreamOK := true // true when there's nothing upstream to fail, or upstream succeeded

	// Use upstream service if configured (tasks.md T018)
	if h.upstreamService != nil {
		upstreamKeys, err := h.upstreamService.GetPublicKeys(c.Request.Context())
		if err != nil || upstreamKeys == nil {
			// Upstream transiently failed — serve the local key but do NOT
			// poison the cache with a degraded snapshot.
			upstreamOK = false
		} else {
			// Convert upstream public keys to our format (structure now matches directly)
			for _, key := range upstreamKeys.ProfilePropertyKeys {
				publicKeys.ProfilePropertyKeys = append(publicKeys.ProfilePropertyKeys, dto.KeyPair{
					PublicKey: key.PublicKey,
				})
			}
			for _, key := range upstreamKeys.PlayerCertificateKeys {
				publicKeys.PlayerCertificateKeys = append(publicKeys.PlayerCertificateKeys, dto.KeyPair{
					PublicKey: key.PublicKey,
				})
			}
		}
	}

	// Always include our own public key
	publicKeys.ProfilePropertyKeys = append(publicKeys.ProfilePropertyKeys, h.myPubKey)
	publicKeys.PlayerCertificateKeys = append(publicKeys.PlayerCertificateKeys, h.myPubKey)

	c.JSON(http.StatusOK, publicKeys)

	// Cache only authoritative results so a transient upstream blip can't
	// pin the server into degraded mode until restart.
	if upstreamOK {
		h.storeCached(&publicKeys)
	}
}
