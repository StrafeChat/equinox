package users

import (
	"context"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/nebula"
	"github.com/StrafeChat/equinox/internal/safego"
)

func (h *Handler) updateProfile(ctx context.Context, uid int64, patch *auth.ProfileUpdate) (*auth.User, error) {
	if patch.Avatar == nil && patch.Banner == nil {
		return h.userRepo.UpdateProfile(ctx, uid, patch)
	}
	u, old, err := h.userRepo.ReplaceProfileImages(ctx, uid, patch)
	if err == nil && u != nil && h.cfg != nil && !u.IsRemote() {
		ReleaseProfileImages(ctx, h.cfg.Nebula, uid, old, auth.ProfileImages{Avatar: u.Avatar, Banner: u.Banner})
	}
	return u, err
}

// ReleaseProfileImages removes uploads displaced by a successful profile change
// or account deletion. An avatar and banner can refer to the same object.
func ReleaseProfileImages(ctx context.Context, neb config.NebulaConfig, uid int64, old, current auth.ProfileImages) {
	if strings.TrimSpace(neb.BaseURL) == "" || strings.TrimSpace(neb.UploadSecret) == "" {
		return
	}
	bases := []string{nebula.PublicBase(neb.BaseURL, neb.PublicURL), strings.TrimRight(strings.TrimSpace(neb.BaseURL), "/")}
	keys := map[string]bool{}
	for _, raw := range []string{old.Avatar, old.Banner} {
		if key := ownProfileImageKey(bases, uid, raw); key != "" {
			keys[key] = true
		}
	}
	for _, raw := range []string{current.Avatar, current.Banner} {
		if i := strings.IndexAny(raw, "?#"); i >= 0 {
			raw = raw[:i]
		}
		delete(keys, ownProfileImageKey(bases, uid, raw))
	}
	if len(keys) == 0 {
		return
	}
	bg := context.WithoutCancel(ctx)
	safego.Go("users", func() {
		ctx, cancel := context.WithTimeout(bg, 15*time.Second)
		defer cancel()
		for key := range keys {
			if err := nebula.Delete(ctx, neb.BaseURL, neb.UploadSecret, key); err != nil {
				logger.Err("users", err, map[string]any{"stage": "release profile image", "user_id": uid})
			}
		}
	})
}

// PATCH may point to any CDN object. Delete only a plain filename directly
// under this account's own upload directory on this instance.
func ownProfileImageKey(bases []string, uid int64, raw string) string {
	for _, base := range bases {
		if base == "" {
			continue
		}
		for _, kind := range []profileImageKind{imageAvatar, imageBanner} {
			prefix := string(kind) + "/" + id.Format(uid) + "/"
			name, ok := strings.CutPrefix(strings.TrimSpace(raw), base+"/v1/"+prefix)
			if ok && name != "" && name != "." && !strings.Contains(name, "..") && !strings.ContainsAny(name, "/%\\?#") {
				return prefix + name
			}
		}
	}
	return ""
}
