package webhooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/nebula"
)

// A webhook's own avatar is uploaded like Discord's (a data: URI in JSON, or a multipart
// part named "avatar") and kept on this instance's Nebula under webhooks/<id>/<hash>.<ext>.
// A per-message avatar_url is not stored as a file: it is a URL served through the media
// proxy.

// AvatarStore puts and removes a webhook's avatar image; nebulaStore is the real one.
type AvatarStore interface {
	Configured() bool
	MaxBytes() int
	Put(ctx context.Context, key string, data []byte, contentType string) (url string, err error)
	Delete(ctx context.Context, url string)
}

type nebulaStore struct {
	baseURL, publicURL, secret string
	maxBytes                   int
}

func (n nebulaStore) Configured() bool {
	return strings.TrimSpace(n.baseURL) != "" && strings.TrimSpace(n.secret) != ""
}

func (n nebulaStore) MaxBytes() int {
	if n.maxBytes <= 0 {
		return 8 << 20
	}
	return n.maxBytes
}

func (n nebulaStore) Put(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	if err := nebula.Put(ctx, n.baseURL, n.secret, key, bytes.NewReader(data), contentType, int64(len(data))); err != nil {
		return "", err
	}
	return nebula.ObjectURL(n.baseURL, n.publicURL, key), nil
}

func (n nebulaStore) Delete(ctx context.Context, url string) {
	key := nebula.KeyFromURL(url)
	if key == "" || !strings.HasPrefix(key, "webhooks/") {
		return
	}
	if err := nebula.Delete(ctx, n.baseURL, n.secret, key); err != nil {
		logger.Err("webhooks", err, map[string]any{"step": "delete avatar"})
	}
}

// avatarTypes are the image types an avatar may be, by sniffed content type.
var avatarTypes = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/gif":  "gif",
	"image/webp": "webp",
}

// DecodeDataURI reads a data:image/...;base64,... avatar (Discord's form).
func DecodeDataURI(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	head, body, ok := strings.Cut(raw, ",")
	if !ok || !strings.HasPrefix(head, "data:image/") || !strings.HasSuffix(head, ";base64") {
		return nil, ErrInvalidAvatar
	}
	data, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(body); err != nil {
			return nil, ErrInvalidAvatar
		}
	}
	return data, nil
}

// storeAvatar checks an image and stores it for the webhook, returning its URL.
func (s *Service) storeAvatar(ctx context.Context, webhookID int64, data []byte) (string, error) {
	if s.avatars == nil || !s.avatars.Configured() {
		return "", ErrUploadsOff
	}
	if len(data) == 0 || len(data) > s.avatars.MaxBytes() {
		return "", ErrInvalidAvatar
	}
	ct := http.DetectContentType(data)
	ext, ok := avatarTypes[ct]
	if !ok {
		return "", ErrInvalidAvatar
	}
	sum := sha256.Sum256(data)
	key := "webhooks/" + id.Format(webhookID) + "/" + hex.EncodeToString(sum[:8]) + "." + ext
	url, err := s.avatars.Put(ctx, key, data, ct)
	if err != nil {
		logger.Err("webhooks", err, map[string]any{"webhook_id": webhookID, "step": "store avatar"})
		return "", ErrInvalidAvatar
	}
	return url, nil
}
