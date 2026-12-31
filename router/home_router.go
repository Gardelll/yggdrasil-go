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
	"context"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
	"yggdrasil-go/dto"
	"yggdrasil-go/service"
)

// publicKeysCacheTTL bounds how long a cached PublicKeys response is reused
// before the handler refreshes it from upstream. This lets the server pick up
// upstream key rotations / recoveries without a restart.
const publicKeysCacheTTL = 5 * time.Minute

// publicKeysUpstreamTimeout bounds the shared upstream fetch. It replaces the
// caller's request deadline, which cannot be used once the result is shared by
// every waiter parked in singleflight.
const publicKeysUpstreamTimeout = 15 * time.Second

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

	// 缓存 miss / TTL 失效 / 上游瞬态失败时合并并发请求，避免把客户端
	// 突发流量原样放大到上游：N 个并发 /publickeys 只会触发 1 次
	// GetPublicKeys，其它请求共享结果。键固定，因为响应与请求无关。
	sf singleflight.Group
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

// publicKeysResult 是 singleflight 合并并发请求时的返回值。pk 始终非 nil。
type publicKeysResult struct {
	pk         *dto.PublicKeys
	upstreamOK bool
}

func (h *homeRouterImpl) PublicKeys(c *gin.Context) {
	if cached := h.loadCached(); cached != nil {
		c.JSON(http.StatusOK, cached)
		return
	}

	// 并发 N 个请求同时撞 miss 时只让其中一个真正向上游发起 GetPublicKeys，
	// 其余共享结果。键写常量即可，因为响应内容与请求参数无关。
	v, _, _ := h.sf.Do("publickeys", func() (interface{}, error) {
		// Double-check：等到 singleflight 取得令牌时缓存可能已被先到者写入。
		if cached := h.loadCached(); cached != nil {
			return publicKeysResult{pk: cached, upstreamOK: true}, nil
		}
		publicKeys := dto.PublicKeys{}
		upstreamOK := true

		if h.upstreamService != nil {
			// 用与发起者请求解绑的 context：singleflight 下这次上游调用的结果是
			// 所有等待者共享的，如果沿用 c.Request.Context()，抢到令牌的那个客户端
			// 一断线（或它自己超时）就会取消上游请求，于是缓存不写、upstreamOK
			// 变 false，同时排队的 N 个请求全部拿到只含本地公钥的降级响应 ——
			// 客户端便无法校验上游签发的玩家证书。超时另行设定，不至于无限等待。
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), publicKeysUpstreamTimeout)
			upstreamKeys, err := h.upstreamService.GetPublicKeys(ctx)
			cancel()
			if err != nil || upstreamKeys == nil {
				upstreamOK = false
			} else {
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

		publicKeys.ProfilePropertyKeys = append(publicKeys.ProfilePropertyKeys, h.myPubKey)
		publicKeys.PlayerCertificateKeys = append(publicKeys.PlayerCertificateKeys, h.myPubKey)

		result := publicKeysResult{pk: &publicKeys, upstreamOK: upstreamOK}
		if upstreamOK {
			h.storeCached(&publicKeys)
		}
		return result, nil
	})
	result := v.(publicKeysResult)
	c.JSON(http.StatusOK, result.pk)
}
