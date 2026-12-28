package spaces

import (
	"context"
	"errors"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/profilemedia"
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

// UpdateSpaceIcon and UpdateSpaceBanner are also called with URL-only writes
// from peers. Only the local multipart path may publish a managed object.
func (s *Service) UpdateSpaceIcon(ctx context.Context, actorID, spaceID int64, raw string) (*Space, error) {
	sp, _, err := s.setSpaceImage(ctx, actorID, spaceID, profilemedia.SpaceIcon, raw, false)
	return sp, err
}
func (s *Service) UpdateSpaceBanner(ctx context.Context, actorID, spaceID int64, raw string) (*Space, error) {
	sp, _, err := s.setSpaceImage(ctx, actorID, spaceID, profilemedia.SpaceBanner, raw, false)
	return sp, err
}

var errUploadSpaceImage = errors.New("upload the space image instead of reusing a managed URL")

// The second result means the pointer may have been published. A read or relay
// can fail *after* a successful write: never unlink the upload in that case.
func (s *Service) setSpaceImage(ctx context.Context, actorID, spaceID int64, slot profilemedia.Slot, raw string, fresh bool) (*Space, bool, error) {
	kind := "icon"
	if slot == profilemedia.SpaceBanner {
		kind = "banner"
	}
	if !fresh && !profilemedia.Linkable(raw) {
		return nil, false, errUploadSpaceImage
	}
	origin, err := s.repo.ImageOrigin(ctx, spaceID)
	if err != nil {
		return nil, false, err
	}
	if origin != "" {
		if fresh {
			return nil, false, ErrRemoteSpace
		}
		if s.fed == nil {
			return nil, false, ErrFederationOff
		}
		u, err := s.remoteActor(ctx, actorID)
		if err != nil {
			return nil, false, err
		}
		sp, err := s.fed.RemoteSetSpaceImage(ctx, origin, spaceID, u, kind, raw)
		return sp, true, err
	}
	if err := s.CanManageSpace(ctx, actorID, spaceID); err != nil {
		return nil, false, err
	}
	old, err := s.repo.SwapSpaceImage(ctx, spaceID, slot, raw, time.Now().UTC())
	if errors.Is(err, profilemedia.ErrGone) {
		return nil, false, ErrSpaceNotFound
	}
	if err != nil {
		return nil, errors.Is(err, profilemedia.ErrUnknown), err
	}
	if old != raw {
		s.images.Release(ctx, spaceID, slot, old)
	}
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, true, err
	}
	if sp == nil {
		return nil, true, ErrSpaceNotFound
	}
	if s.redis != nil {
		s.publishToSpaceChannel(ctx, stargate.InSpace(spaceID), "SPACE_UPDATE", spaceToEventPayload(sp))
	}
	s.fedSpaceUpdated(ctx, sp)
	s.audit(ctx, spaceID, actorID, AuditSpaceUpdate, id.Format(spaceID), map[string]change{kind: {Old: old, New: raw}}, "")
	return sp, true, nil
}
