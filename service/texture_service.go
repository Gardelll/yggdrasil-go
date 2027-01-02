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
	"bytes"
	"context"
	"errors"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"
	"yggdrasil-go/model"
	"yggdrasil-go/util"
)

type TextureService interface {
	GetTexture(hash string) ([]byte, error)
	SetTexture(accessToken string, profileId uuid.UUID, skinUrl string, textureType string, model *model.ModelType) error
	UploadTexture(accessToken string, profileId uuid.UUID, skinReader io.Reader, textureType string, model *model.ModelType) error
	DeleteTexture(accessToken string, profileId uuid.UUID, textureType string) error
}

type textureServiceImpl struct {
	tokenService   TokenService
	db             *gorm.DB
	outboundClient *http.Client
}

func NewTextureService(tokenService TokenService, db *gorm.DB) TextureService {
	textureService := textureServiceImpl{
		tokenService:   tokenService,
		db:             db,
		outboundClient: util.SafeOutboundHTTPClient(10 * time.Second),
	}
	return &textureService
}

func (t *textureServiceImpl) GetTexture(hash string) ([]byte, error) {
	texture := model.Texture{}
	if err := t.db.First(&texture, "hash = ?", hash).Error; err == nil {
		return texture.Data, nil
	} else {
		err := util.YggdrasilError{
			Status:       http.StatusNotFound,
			ErrorCode:    "Not Found",
			ErrorMessage: "Texture Not Found",
		}
		return nil, &err
	}
}

func (t *textureServiceImpl) SetTexture(accessToken string, profileId uuid.UUID, skinUrl string, textureType string, modelType *model.ModelType) error {
	token, ok := t.tokenService.GetToken(accessToken)
	if !ok || token.GetAvailableLevel() != model.Valid {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	if token.SelectedProfile.Id != profileId {
		return util.NewForbiddenOperationError("Profile mismatch.")
	}
	var count int64
	if err := t.db.Model(&model.User{}).Where("id = ?", profileId).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return util.NewForbiddenOperationError(util.MessageProfileNotFound)
	}
	skinDownloadUrl, err := util.ValidateOutboundURL(skinUrl)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, skinDownloadUrl.String(), nil)
	if err != nil {
		return util.NewIllegalArgumentError("Invalid skin url: " + err.Error())
	}
	response, err := t.outboundClient.Do(req)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "blocked") ||
			strings.Contains(strings.ToLower(err.Error()), "refused") {
			return util.NewIllegalArgumentError("Refusing to fetch from blocked host")
		}
		return util.NewIllegalArgumentError("Failed to fetch texture from URL")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return util.NewIllegalArgumentError("Failed to fetch texture from URL")
	}
	if response.ContentLength > 1048576 {
		return util.NewIllegalArgumentError("File too large(more than 1MiB)")
	}
	reader := io.LimitReader(response.Body, 1048576)
	var header bytes.Buffer
	conf, _, err := image.DecodeConfig(io.TeeReader(reader, &header))
	if err != nil || conf.Width <= 0 || conf.Height <= 0 || conf.Width > 1024 || conf.Height > 1024 {
		return util.NewIllegalArgumentError("Image too large(max 1024 pixels each dimension)")
	}
	im, _, err := image.Decode(io.MultiReader(&header, reader))
	if err != nil {
		return err
	}
	// Re-verify session after potentially slow outbound download.
	if token, ok := t.tokenService.GetToken(accessToken); !ok ||
		token.GetAvailableLevel() != model.Valid || token.SelectedProfile.Id != profileId {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	user := model.User{ID: profileId}
	err = t.saveTexture(&user, im, textureType, modelType)
	if err != nil {
		return err
	}
	profile, err := user.Profile()
	if err == nil {
		t.tokenService.UpdateProfile(user.ID, profile)
	}
	return nil
}

func (t *textureServiceImpl) UploadTexture(accessToken string, profileId uuid.UUID, skinReader io.Reader, textureType string, modelType *model.ModelType) error {
	token, ok := t.tokenService.GetToken(accessToken)
	if !ok || token.GetAvailableLevel() != model.Valid {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	if token.SelectedProfile.Id != profileId {
		return util.NewForbiddenOperationError("Profile mismatch.")
	}
	var count int64
	if err := t.db.Model(&model.User{}).Where("id = ?", profileId).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return util.NewForbiddenOperationError(util.MessageProfileNotFound)
	}
	reader := io.LimitReader(skinReader, 1048576)
	var header bytes.Buffer
	conf, _, err := image.DecodeConfig(io.TeeReader(reader, &header))
	if err != nil || conf.Width <= 0 || conf.Height <= 0 || conf.Width > 1024 || conf.Height > 1024 {
		return util.NewIllegalArgumentError("Image too large(max 1024 pixels each dimension)")
	}
	im, _, err := image.Decode(io.MultiReader(&header, reader))
	if err != nil {
		return err
	}
	user := model.User{ID: profileId}
	err = t.saveTexture(&user, im, textureType, modelType)
	if err != nil {
		return err
	}
	profile, err := user.Profile()
	if err == nil {
		t.tokenService.UpdateProfile(user.ID, profile)
	}
	return nil
}

func lockUserForTextureTx(tx *gorm.DB, profileId uuid.UUID) (model.User, error) {
	if tx.Dialector.Name() == "sqlite" {
		if err := tx.Model(&model.User{}).Where("id = ?", profileId).UpdateColumn("id", gorm.Expr("id")).Error; err != nil {
			return model.User{}, err
		}
	}
	var current model.User
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, profileId).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.User{}, util.NewForbiddenOperationError(util.MessageProfileNotFound)
		}
		return model.User{}, err
	}
	return current, nil
}

func decrementOrDeleteTextureTx(tx *gorm.DB, hash string) error {
	res := tx.Model(&model.Texture{}).Where("hash = ? AND used > 1", hash).Update("used", gorm.Expr("used - 1"))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	return tx.Where("hash = ? AND used <= 1", hash).Delete(&model.Texture{}).Error
}

func (t *textureServiceImpl) DeleteTexture(accessToken string, profileId uuid.UUID, textureType string) error {
	token, ok := t.tokenService.GetToken(accessToken)
	if !ok || token.GetAvailableLevel() != model.Valid {
		return util.NewForbiddenOperationError(util.MessageInvalidToken)
	}
	if token.SelectedProfile.Id != profileId {
		return util.NewForbiddenOperationError("Profile mismatch.")
	}
	textureType = strings.ToUpper(textureType)
	if textureType != "SKIN" && textureType != "CAPE" {
		textureType = "SKIN"
	}
	var updatedProfile *model.Profile
	if err := t.db.Transaction(func(tx *gorm.DB) error {
		current, err := lockUserForTextureTx(tx, profileId)
		if err != nil {
			return err
		}
		profile, err := current.Profile()
		if err != nil {
			return err
		}
		hash, ok := profile.Textures[textureType]
		if !ok {
			return util.NewForbiddenOperationError(util.MessageProfileNotFound)
		}
		delete(profile.Textures, textureType)
		if err := decrementOrDeleteTextureTx(tx, hash); err != nil {
			return err
		}
		current.SetProfile(profile)
		if err := tx.Model(&model.User{}).Where("id = ?", current.ID).
			Update("serialized_textures", current.SerializedTextures).Error; err != nil {
			return err
		}
		updatedProfile = profile
		return nil
	}); err != nil {
		return err
	}
	t.tokenService.UpdateProfile(profileId, updatedProfile)
	return nil
}

func (t *textureServiceImpl) saveTexture(user *model.User, skinImage image.Image, textureType string, modelType *model.ModelType) error {
	var modelValue model.ModelType
	if modelType != nil && *modelType == model.ALEX {
		modelValue = *modelType
	} else {
		modelValue = model.STEVE
	}
	textureType = strings.ToUpper(textureType)
	if textureType != "SKIN" && textureType != "CAPE" {
		textureType = "SKIN"
	}
	return t.db.Transaction(func(tx *gorm.DB) error {
		current, err := lockUserForTextureTx(tx, user.ID)
		if err != nil {
			return err
		}
		profile, err := current.Profile()
		if err != nil {
			return err
		}
		if textureType == "SKIN" {
			profile.ModelType = modelValue
		}
		hash := model.ComputeTextureId(skinImage)
		oldHash, oldExist := profile.Textures[textureType]
		texture := model.Texture{}
		if err := tx.First(&texture, "hash = ?", hash).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			// Texture does not exist, create new texture with used = 1
			texture.Hash = hash
			texture.Used = 1
			buffer := bytes.Buffer{}
			if err := png.Encode(&buffer, skinImage); err != nil {
				return err
			}
			texture.Data = buffer.Bytes()
			if err := tx.Create(&texture).Error; err != nil {
				return err
			}
		} else {
			// Texture already exists
			// Increment reference count if:
			// - First time setting texture (!oldExist), OR
			// - Replacing with different texture (oldHash != hash)
			// Do NOT increment if re-uploading same texture (oldHash == hash)
			if !oldExist || oldHash != hash {
				if err := tx.Model(&model.Texture{}).Where("hash = ?", hash).
					Update("used", gorm.Expr("used + ?", 1)).Error; err != nil {
					return err
				}
			}
		}
		if oldExist && oldHash != hash {
			if err := decrementOrDeleteTextureTx(tx, oldHash); err != nil {
				return err
			}
		}
		profile.Textures[textureType] = hash
		current.SetProfile(profile)
		if err := tx.Model(&model.User{}).Where("id = ?", current.ID).Updates(map[string]any{
			"profile_model_type":  current.ProfileModelType,
			"serialized_textures": current.SerializedTextures,
		}).Error; err != nil {
			return err
		}
		*user = current
		return nil
	})
}
