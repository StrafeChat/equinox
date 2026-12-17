package spaces

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/stargate"
)

var (
	// ErrNotOfficialSpace is returned when a space not marked official tries to claim a
	// vanity link. Only instance administrators may mark a space official.
	ErrNotOfficialSpace = errors.New("only official spaces can have a vanity link")
	// ErrInvalidVanityCode is returned for a malformed vanity code (or one outside 2-32
	// characters).
	ErrInvalidVanityCode = errors.New("vanity link must be 2-32 lowercase letters, numbers or hyphens, and start and end with a letter or number")
	// ErrVanityTaken is returned when an invite code or another space already owns the code.
	ErrVanityTaken = errors.New("that vanity link is already in use")
	// ErrVanityReserved is returned for a code the instance keeps for itself.
	ErrVanityReserved = errors.New("that vanity link is reserved")
)

// vanityCodeRe is the same shape the client validates: lowercase letters, digits and
// hyphens, 2-32 characters, starting and ending with a letter or digit.
var vanityCodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}[a-z0-9]$`)

// reservedVanityCodes are words a vanity link may not claim, so a short link cannot pretend
// to be an instance page or a route of its own.
var reservedVanityCodes = map[string]bool{
	"about": true, "admin": true, "administrator": true, "api": true, "app": true,
	"auth": true, "blog": true, "channels": true, "contact": true, "developers": true,
	"discover": true, "discord": true, "docs": true, "download": true, "downloads": true,
	"explore": true, "home": true, "invite": true, "login": true, "logout": true,
	"me": true, "new": true, "oauth": true, "official": true, "pricing": true,
	"privacy": true, "register": true, "rooms": true, "security": true, "settings": true,
	"signin": true, "signup": true, "spaces": true, "sso": true, "status": true,
	"strafe": true, "strafechat": true, "support": true, "terms": true, "users": true,
	"vanity": true, "widget": true,
}

// normalizeVanityCode trims and lowercases a requested code and checks its shape. An empty
// string is valid and means "no vanity link".
func normalizeVanityCode(raw string) (string, error) {
	code := strings.ToLower(strings.TrimSpace(raw))
	if code == "" {
		return "", nil
	}
	if !vanityCodeRe.MatchString(code) {
		return "", ErrInvalidVanityCode
	}
	if reservedVanityCodes[code] {
		return "", ErrVanityReserved
	}
	return code, nil
}

// SetVanityURL sets or clears an official space's vanity link. Requires Manage Space,
// Administrator, or the owner, and the space must be hosted here. The code is claimed with
// a lightweight transaction so two spaces cannot race for the same one, and the change is
// audited and announced to the space's members (and mirrors, through the space update).
// Passing an empty code clears the link.
func (s *Service) SetVanityURL(ctx context.Context, actorID, spaceID int64, raw string) (*Space, error) {
	if err := s.assertLocal(ctx, spaceID); err != nil {
		return nil, err
	}
	sp, err := s.canManageInvites(ctx, actorID, spaceID)
	if err != nil {
		return nil, err
	}
	code, err := normalizeVanityCode(raw)
	if err != nil {
		return nil, err
	}
	if code != "" && !sp.Official {
		return nil, ErrNotOfficialSpace
	}
	old := sp.VanityURLCode
	if code == old {
		return sp, nil
	}

	now := time.Now().UTC()
	claimed := false
	if code != "" {
		// An invite code owns this path already; a vanity link must never shadow it.
		inv, err := s.repo.GetInviteByCode(ctx, code)
		if err != nil {
			return nil, err
		}
		if inv != nil {
			return nil, ErrVanityTaken
		}
		applied, err := s.repo.ClaimVanityCode(ctx, code, spaceID, now)
		if err != nil {
			return nil, err
		}
		if !applied {
			return nil, ErrVanityTaken
		}
		claimed = true
	}

	if err := s.repo.UpdateSpaceFields(ctx, spaceID, map[string]interface{}{
		"vanity_url_code": code,
		"updated_at":      now,
	}); err != nil {
		if claimed {
			_ = s.repo.ReleaseVanityCode(ctx, code, spaceID)
		}
		return nil, err
	}
	if old != "" {
		if err := s.repo.ReleaseVanityCode(ctx, old, spaceID); err != nil {
			// The stale claim cannot resolve (hostedVanity checks the space row still
			// carries the code), so leaving it behind is safer than failing a save whose
			// new code already committed.
			logger.Err("spaces", err, map[string]any{"space_id": spaceID, "vanity_code": old})
		}
	}

	changes := map[string]change{}
	diff(changes, "vanity_url_code", old, code)
	s.audit(ctx, spaceID, actorID, AuditVanityUpdate, "", changes, "")

	sp.VanityURLCode = code
	sp.UpdatedAt = now
	if s.redis != nil {
		s.publishToSpaceChannel(ctx, stargate.InSpace(spaceID), "SPACE_UPDATE", spaceToEventPayload(sp))
	}
	s.fedSpaceUpdated(ctx, sp)
	return sp, nil
}

// hostedVanity resolves a vanity code to a space hosted here. It is deliberately stricter
// than the lookup table: the space must still carry the code and must not be a mirror, so a
// stale claim after a failed release can never route a join or preview.
func (s *Service) hostedVanity(ctx context.Context, code string) (int64, bool, error) {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return 0, false, nil
	}
	spaceID, ok, err := s.repo.GetVanitySpaceID(ctx, code)
	if err != nil || !ok {
		return 0, false, err
	}
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil || sp == nil {
		return 0, false, err
	}
	if sp.VanityURLCode != code || s.mirrorOrigin(ctx, spaceID) != "" {
		return 0, false, nil
	}
	return spaceID, true, nil
}
