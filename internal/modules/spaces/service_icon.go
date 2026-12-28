package spaces

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/nebula"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// CanManageSpace: Manage Space or Administrator (owner implicitly). The icon handler
// checks this before accepting the upload so an unauthorised member can't fill Nebula.
func (s *Service) CanManageSpace(ctx context.Context, actorID, spaceID int64) error {
	// On a mirror this is the local copy of the roles, which is what the origin will
	// check too; the write itself is forwarded by the method that follows.
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !permissions.Has(base, permissions.PermManageSpace) && !permissions.Has(base, permissions.PermAdministrator) {
		return ErrInsufficientSpacePermission
	}
	return nil
}

// UpdateSpaceIcon sets the space icon URL (caller uploads to Nebula first). Requires PermManageSpace or owner.
func (s *Service) UpdateSpaceIcon(ctx context.Context, actorID, spaceID int64, iconURL string) (*Space, error) {
	return s.updateSpaceImage(ctx, actorID, spaceID, "icon", iconURL)
}

// UpdateSpaceBanner sets the space banner URL (caller uploads to Nebula first), or removes the
// banner when bannerURL is empty. Requires PermManageSpace or owner.
func (s *Service) UpdateSpaceBanner(ctx context.Context, actorID, spaceID int64, bannerURL string) (*Space, error) {
	return s.updateSpaceImage(ctx, actorID, spaceID, "banner", bannerURL)
}

func (s *Service) updateSpaceImage(ctx context.Context, actorID, spaceID int64, kind, url string) (*Space, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteSetSpaceImage(ctx, origin, spaceID, actor, kind, url)
	}
	if err := s.CanManageSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	old, err := s.repo.ReplaceSpaceImage(ctx, spaceID, kind, url, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if old != url {
		s.releaseSpaceImage(ctx, spaceID, old, true)
	}
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil {
		return nil, ErrSpaceNotFound
	}
	if s.redis != nil {
		s.publishToSpaceChannel(ctx, stargate.InSpace(spaceID), "SPACE_UPDATE", spaceToEventPayload(sp))
	}
	s.fedSpaceUpdated(ctx, sp)
	changed := change{New: url}
	if kind == "banner" {
		changed.Old = old
	}
	s.audit(ctx, spaceID, actorID, AuditSpaceUpdate, id.Format(spaceID), map[string]change{kind: changed}, "")
	return sp, nil
}

// Only keys minted by PostSpaceIcon and PostSpaceBanner are ours to remove.
// A federated update can carry arbitrary URLs, including another space's.
var spaceImageName = regexp.MustCompile("^[0-9a-f]{16}[.](png|jpe?g|gif|webp)$")

func (s *Service) localSpaceImageKey(spaceID int64, raw string) string {
	if raw == "" || s.cfg == nil {
		return ""
	}
	neb := s.cfg.Nebula
	for _, base := range []string{neb.BaseURL, neb.PublicURL} {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if base == "" {
			continue
		}
		for _, folder := range []string{"spaces/icons/", "spaces/banners/"} {
			prefix := folder + id.Format(spaceID) + "/"
			if name, ok := strings.CutPrefix(raw, base+"/v1/"+prefix); ok && spaceImageName.MatchString(name) {
				return prefix + name
			}
		}
	}
	return ""
}

func (s *Service) releaseSpaceImage(ctx context.Context, spaceID int64, raw string, checkReferences bool) {
	key := s.localSpaceImageKey(spaceID, raw)
	if key == "" {
		return
	}
	neb := s.cfg.Nebula
	if strings.TrimSpace(neb.BaseURL) == "" || strings.TrimSpace(neb.UploadSecret) == "" {
		return
	}
	bg := context.WithoutCancel(ctx)
	s.later(func() {
		memberBlobReleases <- struct{}{}
		defer func() { <-memberBlobReleases }()
		ctx, cancel := context.WithTimeout(bg, 10*time.Second)
		defer cancel()
		if checkReferences {
			sp, err := s.repo.GetByID(ctx, spaceID)
			if err != nil || sp == nil {
				return
			}
			for _, ref := range []string{sp.Icon, sp.Banner} {
				if i := strings.IndexAny(ref, "?#"); i >= 0 {
					ref = ref[:i]
				}
				if s.localSpaceImageKey(spaceID, ref) == key {
					return
				}
			}
		}
		if err := nebula.Delete(ctx, neb.BaseURL, neb.UploadSecret, key); err != nil {
			logger.Err("spaces", err, map[string]any{"stage": "space image", "space_id": spaceID})
		}
	})
}
