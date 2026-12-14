package server

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"golang.org/x/image/draw"

	"github.com/krillinai/Clawee/server/internal/accounts"
)

const (
	dshAvatarSide      = 96
	dshAvatarMaxSide   = 4096
	dshAvatarMaxPixels = 4 << 20
)

type dshAvatarThumbnail struct {
	ContentType string `json:"content_type"`
	Data        []byte `json:"data_base64"` // encoding/json encodes []byte as standard base64.
}

func handleDSHMe(service *accounts.Service) gin.HandlerFunc {
	// Limit image work across all sources. A busy avatar service must not block the profile.
	avatarSlots := make(chan struct{}, 4)
	return func(c *gin.Context) {
		account := c.MustGet(dshAccountContextKey).(accounts.Account)
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"user_id": account.UserID,
			"name":    account.Name,
			"avatar":  readDSHAvatar(c.Request.Context(), service, account.UserID, avatarSlots),
		}})
	}
}

func readDSHAvatar(ctx context.Context, service *accounts.Service, userID string, slots chan struct{}) *dshAvatarThumbnail {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return nil
	}
	avatar, err := service.AccountAvatar(ctx, userID)
	if err != nil {
		return nil
	}
	return makeDSHAvatarThumbnail(avatar)
}

func makeDSHAvatarThumbnail(avatar accounts.AccountAvatar) *dshAvatarThumbnail {
	data := avatar.Data
	if len(data) == 0 || len(data) > maxAccountAvatarBytes {
		return nil
	}
	if avatar.Source == accounts.AvatarSourceGenerated && strings.EqualFold(strings.TrimSpace(avatar.ContentType), "image/svg+xml") {
		return &dshAvatarThumbnail{ContentType: "image/svg+xml", Data: data}
	}
	contentType := http.DetectContentType(data)
	if contentType != "image/jpeg" && contentType != "image/png" {
		return nil
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > dshAvatarMaxSide || config.Height > dshAvatarMaxSide || config.Width*config.Height > dshAvatarMaxPixels {
		return nil
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width != config.Width || height != config.Height {
		return nil
	}
	if longest := max(width, height); longest > dshAvatarSide {
		width = max(1, width*dshAvatarSide/longest)
		height = max(1, height*dshAvatarSide/longest)
	}
	thumbnail := image.NewNRGBA(image.Rect(0, 0, width, height))
	draw.ApproxBiLinear.Scale(thumbnail, thumbnail.Bounds(), source, bounds, draw.Src, nil)
	var out bytes.Buffer
	if contentType == "image/jpeg" {
		err = jpeg.Encode(&out, thumbnail, nil)
	} else {
		err = png.Encode(&out, thumbnail)
	}
	if err != nil {
		return nil
	}
	return &dshAvatarThumbnail{ContentType: contentType, Data: out.Bytes()}
}
