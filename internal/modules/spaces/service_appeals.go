package spaces

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// Ban appeals. A banned person may ask once per ban to be let back in; the moderators who can
// ban read it in the ban list. Accepting is lifting the ban (UnbanMember), denying is final
// until the person is unbanned and banned again. The appeal is part of the ban's row, always
// at the instance hosting the space, and goes with it.

// MaxBanAppealRunes caps an appeal's text.
const MaxBanAppealRunes = 1000

const (
	BanAppealOpen   = "open"
	BanAppealDenied = "denied"
)

var (
	ErrNotBanned         = errors.New("you are not banned from this space")
	ErrAlreadyAppealed   = errors.New("you have already appealed this ban")
	ErrInvalidBanAppeal  = errors.New("an appeal needs between 1 and 1000 characters")
	ErrNoOpenBanAppeal   = errors.New("this ban has no open appeal")
	ErrInvalidSpaceRef   = errors.New("invalid space id")
	ErrAppealUnsupported = errors.New("the instance hosting this space does not take ban appeals")
)

// OwnBan is what a banned person may know about their ban. Not the moderator's reason, nor
// who banned them or denied the appeal: those are written for the space's staff.
type OwnBan struct {
	Banned bool       `json:"banned"`
	Since  *time.Time `json:"since,omitempty"`
	// Until is when it lifts itself; absent for a ban that stays.
	Until *time.Time `json:"until,omitempty"`
	// Appeal is "" (none sent yet), "open" or "denied".
	Appeal   string     `json:"appeal,omitempty"`
	AppealAt *time.Time `json:"appeal_at,omitempty"`
}

func ownBan(b *SpaceBan) *OwnBan {
	if b == nil {
		return &OwnBan{}
	}
	since := b.CreatedAt
	return &OwnBan{Banned: true, Since: &since, Until: b.ExpiresAt, Appeal: b.AppealStatus, AppealAt: b.AppealAt}
}

// cleanBanAppeal trims an appeal and checks its length.
func cleanBanAppeal(text string) (string, error) {
	text = strings.TrimSpace(strings.ToValidUTF8(text, ""))
	if n := utf8.RuneCountInString(text); n == 0 || n > MaxBanAppealRunes {
		return "", ErrInvalidBanAppeal
	}
	return text, nil
}

// SpaceRefOf names a space so that it still resolves here after this instance has dropped
// its mirror, which it does when the last member it had in it is banned: the plain id for a
// space hosted here, id@domain (the origin's id) for any other.
func (s *Service) SpaceRefOf(ctx context.Context, spaceID int64) string {
	if f := s.spaceFederation(ctx, spaceID); f != nil {
		return f.OriginID + "@" + f.OriginDomain
	}
	return id.Format(spaceID)
}

// resolveSpaceRef reads a reference SpaceRefOf made, or a mirror's local id: the space's id
// where it is hosted, and that instance's domain ("" for this one).
func (s *Service) resolveSpaceRef(ctx context.Context, raw string) (int64, string, error) {
	if un, err := url.PathUnescape(raw); err == nil {
		raw = un
	}
	rawID, domain := strings.TrimSpace(raw), ""
	if at := strings.LastIndexByte(rawID, '@'); at >= 0 {
		rawID, domain = rawID[:at], strings.ToLower(rawID[at+1:])
		if domain == "" {
			return 0, "", ErrInvalidSpaceRef
		}
	}
	spaceID, err := id.Parse(rawID)
	if err != nil {
		return 0, "", ErrInvalidSpaceRef
	}
	if domain == "" {
		f := s.spaceFederation(ctx, spaceID)
		if f == nil {
			return spaceID, "", nil
		}
		if spaceID, err = id.Parse(f.OriginID); err != nil {
			return 0, "", ErrInvalidSpaceRef
		}
		domain = f.OriginDomain
	}
	if domain == s.localDomain() {
		return spaceID, "", nil
	}
	if s.fed == nil {
		return 0, "", ErrFederationOff
	}
	return spaceID, domain, nil
}

// OwnBanByRef is the caller's own ban from a space hosted here or elsewhere.
func (s *Service) OwnBanByRef(ctx context.Context, userID int64, ref string) (*OwnBan, error) {
	spaceID, origin, err := s.resolveSpaceRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if origin == "" {
		return s.OwnBan(ctx, userID, spaceID)
	}
	user, err := s.remoteActor(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.fed.RemoteOwnBan(ctx, origin, spaceID, user)
}

// OwnBan is a person's own ban from a space hosted here. A space that does not exist reads
// as not banned, so this says nothing about which ids are spaces.
func (s *Service) OwnBan(ctx context.Context, userID, spaceID int64) (*OwnBan, error) {
	ban, err := s.repo.GetBan(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	return ownBan(ban), nil
}

// AppealBanByRef sends the caller's appeal to the instance hosting the space.
func (s *Service) AppealBanByRef(ctx context.Context, userID int64, ref, text string) (*OwnBan, error) {
	text, err := cleanBanAppeal(text)
	if err != nil {
		return nil, err
	}
	spaceID, origin, err := s.resolveSpaceRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if origin == "" {
		return s.AppealBan(ctx, userID, spaceID, text)
	}
	user, err := s.remoteActor(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.fed.RemoteAppealBan(ctx, origin, spaceID, user, text)
}

// AppealBan records a person's one appeal against their ban from a space hosted here.
func (s *Service) AppealBan(ctx context.Context, userID, spaceID int64, text string) (*OwnBan, error) {
	text, err := cleanBanAppeal(text)
	if err != nil {
		return nil, err
	}
	ban, err := s.repo.GetBan(ctx, spaceID, userID)
	if err != nil {
		return nil, err
	}
	if ban == nil {
		return nil, ErrNotBanned
	}
	if ban.AppealStatus != "" {
		return nil, ErrAlreadyAppealed
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	ok, err := s.repo.OpenBanAppeal(ctx, ban, text, now)
	if err != nil {
		return nil, err
	}
	if !ok {
		// The ban was lifted, or a second request got there first.
		if ban, err = s.repo.GetBan(ctx, spaceID, userID); err != nil {
			return nil, err
		}
		if ban == nil {
			return nil, ErrNotBanned
		}
		return nil, ErrAlreadyAppealed
	}
	ban.AppealStatus, ban.AppealAt = BanAppealOpen, &now
	return ownBan(ban), nil
}

// DenyBanAppeal turns down the open appeal on a ban. Requires Ban Members (or Administrator,
// or owner), as lifting the ban does.
func (s *Service) DenyBanAppeal(ctx context.Context, actorID, spaceID, targetUserID int64) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteModerate(ctx, origin, spaceID, actor, "appeal_deny", targetUserID, "")
	}
	if err := s.assertCanBan(ctx, actorID, spaceID); err != nil {
		return err
	}
	ban, err := s.repo.GetBan(ctx, spaceID, targetUserID)
	if err != nil {
		return err
	}
	if ban == nil {
		return ErrNoOpenBanAppeal
	}
	ok, err := s.repo.DenyBanAppeal(ctx, ban, actorID, time.Now().UTC())
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoOpenBanAppeal
	}
	s.audit(ctx, spaceID, actorID, AuditMemberBanAppealDeny, id.Format(targetUserID), nil, "")
	return nil
}

// assertCanBan requires Ban Members, Administrator or ownership of a space hosted here.
func (s *Service) assertCanBan(ctx context.Context, actorID, spaceID int64) error {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return err
	}
	if sp == nil {
		return ErrSpaceNotFound
	}
	if sp.OwnerID == actorID {
		return nil
	}
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	if !permissions.Has(base, permissions.PermBanMembers) && !permissions.Has(base, permissions.PermAdministrator) {
		return ErrMissingPerm
	}
	return nil
}

// appealFederator is the ban-appeal half of the Federator: a banned person asking the
// instance that hosts the space. originSpaceID is that instance's id.
type appealFederator interface {
	RemoteOwnBan(ctx context.Context, origin string, originSpaceID int64, user *auth.User) (*OwnBan, error)
	RemoteAppealBan(ctx context.Context, origin string, originSpaceID int64, user *auth.User, text string) (*OwnBan, error)
}
