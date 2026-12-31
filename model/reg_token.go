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

package model

import (
	"time"
	"yggdrasil-go/util"
)

// RegTokenTTL 是注册/重置邮箱令牌的有效期。service 层缓存 TTL 与 IsValid 的
// 过期判定都从这里取，避免两个常量在不同文件硬编码各自漂移。
const RegTokenTTL = 10 * time.Minute

type RegToken struct {
	CreatedAt   int64  `json:"created_at"`
	AccessToken string `json:"access_token"`
	Email       string `json:"email"`
	// Type 标识此令牌的用途（service.RegTokenType 的整数值），由签发方写入、
	// 由 VerifyToken(expected) 校验，防止 register 与 reset 令牌互换使用。
	// 0 = RegisterToken（兼容旧缓存里没有该字段的旧令牌）。
	Type uint `json:"type"`
	// PasswordResetVersion binds reset links to the account's password at issuance.
	PasswordResetVersion uint64 `json:"password_reset_version,omitempty"`
}

func NewRegToken(email string) (this RegToken) {
	this.Email = email
	this.AccessToken = util.RandomUUID()
	this.CreatedAt = time.Now().UnixMilli()
	return this
}

func (t *RegToken) IsValid() bool {
	d := time.Now().Sub(time.UnixMilli(t.CreatedAt))
	return d < RegTokenTTL
}
