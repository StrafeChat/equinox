package webhooks

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Bridge consent (D-7): may bridges copy a person's messages to other platforms? A person has
// an account default (Settings > Privacy) and a per-space choice; a space is opt-out (the
// default: everyone is copied unless they say no) or opt-in (only those who said yes). The
// effective state for (space, person) is the per-space choice, else the account default when
// it is "deny", else the space's mode. The server applies it to the feed itself; a driver
// never sees who opted out, only BRIDGE_OPTOUT with the copies it must delete.

// Consent values.
const (
	ConsentAllow   = "allow"
	ConsentDeny    = "deny"
	ConsentInherit = "inherit"
	ModeOptOut     = "optout"
	ModeOptIn      = "optin"
)

// consentTTL is how long the consent caches live in Redis.
const consentTTL = time.Hour

// The caches are keyed by a generation that every write bumps (after writing the table), so a
// rebuild that read the tables before a write lands in a key nobody reads any more: dropping
// the key instead would let that rebuild put the old choice back for the cache's hour, and keep
// copying someone who had just opted out. A generation key outlives every cache key written
// under it (it expires a while after its last bump, and those keys expire an hour after their
// write), so losing it only ever falls back to keys that have expired too.
const consentGenTTL = 3 * consentTTL

func (s *Service) spaceConsentBase(spaceID int64) string {
	return s.lim.prefix + "wh:bc:s:" + id.Format(spaceID)
}

func (s *Service) userConsentBase(userID int64) string {
	return s.lim.prefix + "wh:bc:u:" + id.Format(userID)
}

// genKey is the cache key of base's current generation: read it before reading the tables.
func (s *Service) genKey(ctx context.Context, base string) string {
	gen := "0"
	if s.redis != nil {
		if v, err := s.redis.Get(ctx, base+":g").Result(); err == nil && v != "" {
			gen = v
		}
	}
	return base + ":" + gen
}

// bumpGen moves base to a new generation (call it after writing the tables); the generation
// key lives genTTL, longer than any cache key written under it.
func (s *Service) bumpGen(ctx context.Context, base string, genTTL time.Duration) {
	if s.redis == nil {
		return
	}
	pipe := s.redis.TxPipeline()
	pipe.Incr(ctx, base+":g")
	pipe.Expire(ctx, base+":g", genTTL)
	_, _ = pipe.Exec(ctx)
}

func (s *Service) forgetSpaceConsent(ctx context.Context, spaceID int64) {
	s.bumpGen(ctx, s.spaceConsentBase(spaceID), consentGenTTL)
}

func (s *Service) forgetUserConsent(ctx context.Context, userID int64) {
	s.bumpGen(ctx, s.userConsentBase(userID), consentGenTTL)
}

// loadSpaceConsent fills a space's cache under key (its generation, read before the tables):
// field "_m" is the mode (its presence says the hash is built), one field per person who chose
// something.
func (s *Service) loadSpaceConsent(ctx context.Context, spaceID int64, key string) (string, map[int64]string, error) {
	mode, err := s.store.SpaceMode(ctx, spaceID)
	if err != nil {
		return "", nil, err
	}
	if mode != ModeOptIn {
		mode = ModeOptOut
	}
	rows, err := s.store.SpaceConsent(ctx, spaceID)
	if err != nil {
		return "", nil, err
	}
	if s.redis != nil {
		args := make([]interface{}, 0, 2+2*len(rows))
		args = append(args, "_m", mode)
		for uid, st := range rows {
			args = append(args, id.Format(uid), st)
		}
		pipe := s.redis.TxPipeline()
		pipe.HSet(ctx, key, args...)
		pipe.Expire(ctx, key, consentTTL)
		_, _ = pipe.Exec(ctx)
	}
	return mode, rows, nil
}

// spaceMode is a space's mode (optout | optin).
func (s *Service) spaceMode(ctx context.Context, spaceID int64) (string, error) {
	key := s.genKey(ctx, s.spaceConsentBase(spaceID))
	if s.redis != nil {
		if v, err := s.redis.HGet(ctx, key, "_m").Result(); err == nil {
			return v, nil
		}
	}
	mode, _, err := s.loadSpaceConsent(ctx, spaceID, key)
	return mode, err
}

// spaceChoice is a person's choice for a space: allow, deny, or "" (inherit).
func (s *Service) spaceChoice(ctx context.Context, spaceID, userID int64) (string, error) {
	key := s.genKey(ctx, s.spaceConsentBase(spaceID))
	if s.redis != nil {
		if _, err := s.redis.HGet(ctx, key, "_m").Result(); err == nil {
			v, err := s.redis.HGet(ctx, key, id.Format(userID)).Result()
			if err == nil {
				return v, nil
			}
			if errors.Is(err, redis.Nil) {
				return "", nil
			}
		}
	}
	_, rows, err := s.loadSpaceConsent(ctx, spaceID, key)
	if err != nil {
		return "", err
	}
	return rows[userID], nil
}

// accountDefault is a person's account default: deny, allow, or "" (never set).
func (s *Service) accountDefault(ctx context.Context, userID int64) (string, error) {
	key := s.genKey(ctx, s.userConsentBase(userID))
	if s.redis != nil {
		if v, err := s.redis.Get(ctx, key).Result(); err == nil {
			if v == "-" {
				return "", nil
			}
			return v, nil
		}
	}
	v, err := s.store.UserDefault(ctx, userID)
	if err != nil {
		return "", err
	}
	if s.redis != nil {
		cached := v
		if cached == "" {
			cached = "-"
		}
		_ = s.redis.Set(ctx, key, cached, consentTTL).Err()
	}
	return v, nil
}

// effectiveConsent is the rule: the per-space choice, else the account default when it is
// deny, else the space's mode.
func effectiveConsent(choice, account, mode string) bool {
	switch choice {
	case ConsentAllow:
		return true
	case ConsentDeny:
		return false
	}
	if account == ConsentDeny {
		return false
	}
	return mode != ModeOptIn
}

// copied reports whether bridges may copy a person's messages in a space. It fails closed:
// anything unreadable is "no".
func (s *Service) copied(ctx context.Context, spaceID, userID int64) bool {
	if s.store == nil {
		return false
	}
	choice, err := s.spaceChoice(ctx, spaceID, userID)
	if err != nil {
		return false
	}
	if choice == ConsentAllow || choice == ConsentDeny {
		return choice == ConsentAllow
	}
	account, err := s.accountDefault(ctx, userID)
	if err != nil {
		return false
	}
	mode, err := s.spaceMode(ctx, spaceID)
	if err != nil {
		return false
	}
	return effectiveConsent("", account, mode)
}

// ---- reads and writes -----------------------------------------------------------------------

// AccountConsent is GET /users/@me/bridge-consent: the account default (nil when never set).
func (s *Service) AccountConsent(ctx context.Context, actor *auth.User) (*string, error) {
	if s.store == nil {
		return nil, ErrBridgesUnavailable
	}
	v, err := s.store.UserDefault(ctx, actor.ID)
	if err != nil || v == "" {
		return nil, err
	}
	return &v, nil
}

// SetAccountConsent is PUT /users/@me/bridge-consent: "allow", "deny" or "" (unset). Going
// to deny tells the bridges of every space where that turns copying off which of the
// person's messages they copied, so they can remove them.
func (s *Service) SetAccountConsent(ctx context.Context, actor *auth.User, value string) error {
	if s.store == nil || s.bsp == nil {
		return ErrBridgesUnavailable
	}
	switch value {
	case ConsentAllow, ConsentDeny, "":
	default:
		return ErrInvalidConsent
	}
	before, err := s.store.UserDefault(ctx, actor.ID)
	if err != nil {
		return err
	}
	if before == value {
		return nil
	}
	if err := s.store.SetUserDefault(ctx, actor.ID, value); err != nil {
		return err
	}
	s.forgetUserConsent(ctx, actor.ID)
	if value != ConsentDeny {
		return nil
	}
	uid := actor.ID
	s.later(func(ctx context.Context) {
		rows, err := s.bsp.ListSpacesForUser(ctx, uid)
		if err != nil {
			return
		}
		for _, r := range rows {
			choice, err := s.spaceChoice(ctx, r.SpaceID, uid)
			if err != nil || choice != "" {
				continue // the space's own choice decides there
			}
			mode, err := s.spaceMode(ctx, r.SpaceID)
			if err != nil || !effectiveConsent("", before, mode) {
				continue // nothing was being copied
			}
			s.optOut(ctx, r.SpaceID, []int64{uid})
		}
	})
	return nil
}

// SpaceConsentView is GET /spaces/:id/members/@me/bridge-consent.
type SpaceConsentView struct {
	State     string `json:"state"` // inherit | allow | deny
	Mode      string `json:"mode"`  // optout | optin
	Effective string `json:"effective"`
}

// MySpaceConsent is a member's own choice for a space, with the space's mode and what applies.
func (s *Service) MySpaceConsent(ctx context.Context, actor *auth.User, spaceID int64) (*SpaceConsentView, error) {
	if err := s.bridgesReady(); err != nil {
		return nil, err
	}
	if ok, err := s.bsp.IsMember(ctx, spaceID, actor.ID); err != nil {
		return nil, err
	} else if !ok {
		return nil, spaces.ErrSpaceNotFound
	}
	choice, err := s.spaceChoice(ctx, spaceID, actor.ID)
	if err != nil {
		return nil, err
	}
	account, err := s.accountDefault(ctx, actor.ID)
	if err != nil {
		return nil, err
	}
	mode, err := s.spaceMode(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	v := &SpaceConsentView{State: ConsentInherit, Mode: mode, Effective: ConsentDeny}
	if choice != "" {
		v.State = choice
	}
	if effectiveConsent(choice, account, mode) {
		v.Effective = ConsentAllow
	}
	return v, nil
}

// SetMySpaceConsent is PUT /spaces/:id/members/@me/bridge-consent: inherit, allow or deny.
func (s *Service) SetMySpaceConsent(ctx context.Context, actor *auth.User, spaceID int64, state string) (*SpaceConsentView, error) {
	if err := s.bridgesReady(); err != nil {
		return nil, err
	}
	switch state {
	case ConsentInherit, ConsentAllow, ConsentDeny:
	default:
		return nil, ErrInvalidConsent
	}
	before, err := s.MySpaceConsent(ctx, actor, spaceID)
	if err != nil {
		return nil, err
	}
	stored := state
	if state == ConsentInherit {
		stored = ""
	}
	if err := s.store.SetSpaceConsent(ctx, spaceID, actor.ID, stored); err != nil {
		return nil, err
	}
	s.forgetSpaceConsent(ctx, spaceID)
	after, err := s.MySpaceConsent(ctx, actor, spaceID)
	if err != nil {
		return nil, err
	}
	if before.Effective == ConsentAllow && after.Effective == ConsentDeny {
		uid := actor.ID
		s.later(func(ctx context.Context) { s.optOut(ctx, spaceID, []int64{uid}) })
	}
	return after, nil
}

// SpaceMode is GET /spaces/:id/bridge-consent: any member may read the space's mode.
func (s *Service) SpaceMode(ctx context.Context, actor *auth.User, spaceID int64) (string, error) {
	if err := s.bridgesReady(); err != nil {
		return "", err
	}
	if ok, err := s.bsp.IsMember(ctx, spaceID, actor.ID); err != nil {
		return "", err
	} else if !ok {
		return "", spaces.ErrSpaceNotFound
	}
	return s.spaceMode(ctx, spaceID)
}

// SetSpaceMode is PUT /spaces/:id/bridge-consent (Manage Space). Switching to opt-in turns
// copying off for everyone who never opted in: their copied messages go to the drivers as
// BRIDGE_OPTOUT, in the background.
func (s *Service) SetSpaceMode(ctx context.Context, actor *auth.User, spaceID int64, mode, reason string) (string, error) {
	if err := s.bridgesReady(); err != nil {
		return "", err
	}
	if mode != ModeOptIn && mode != ModeOptOut {
		return "", ErrInvalidConsent
	}
	base, err := s.bsp.SpacePermissionBase(ctx, actor.ID, spaceID)
	if errors.Is(err, spaces.ErrNotMember) {
		return "", spaces.ErrSpaceNotFound
	}
	if err != nil {
		return "", err
	}
	if !permissions.Has(base, permissions.PermManageSpace) && !permissions.Has(base, permissions.PermAdministrator) {
		return "", &PermissionError{Permission: "MANAGE_SPACE"}
	}
	before, err := s.spaceMode(ctx, spaceID)
	if err != nil {
		return "", err
	}
	if before == mode {
		return mode, nil
	}
	stored := mode
	if mode == ModeOptOut {
		stored = ""
	}
	if err := s.store.SetSpaceMode(ctx, spaceID, stored); err != nil {
		return "", err
	}
	s.forgetSpaceConsent(ctx, spaceID)
	s.spaces.RecordAudit(ctx, spaceID, actor.ID, spaces.AuditBridgeConsentUpdate, id.Format(spaceID),
		map[string]spaces.AuditChange{"mode": {Old: before, New: mode}}, reason)
	if mode == ModeOptIn {
		s.later(func(ctx context.Context) { s.optOutAll(ctx, spaceID) })
	}
	return mode, nil
}

// optOut sends BRIDGE_OPTOUT to every bridge of the space that copied one of these people's
// messages, with those copies; a bridge that copied none of them hears nothing (it never
// learns who opted out otherwise).
func (s *Service) optOut(ctx context.Context, spaceID int64, userIDs []int64) {
	ids, err := s.store.BridgeIDsBySpace(ctx, spaceID)
	if err != nil {
		logger.Err("webhooks", err, map[string]any{"space_id": spaceID, "step": "optout"})
		return
	}
	for _, bid := range ids {
		b, err := s.repo.Get(ctx, bid)
		if err != nil || b == nil || b.Type != TypeBridge {
			continue
		}
		for _, uid := range userIDs {
			copies, err := s.store.ListAuthorCopies(ctx, b.ID, uid)
			if err != nil || len(copies) == 0 {
				continue
			}
			s.publishDriver(ctx, b, "BRIDGE_OPTOUT", map[string]interface{}{
				"bridge_id": id.Format(b.ID),
				"user_id":   id.Format(uid),
				"external":  externalList(copies, true),
			})
		}
	}
}

// optOutAll is optOut for everyone a space switching to opt-in stops copying: the authors of
// every copied message who did not opt in.
func (s *Service) optOutAll(ctx context.Context, spaceID int64) {
	ids, err := s.store.BridgeIDsBySpace(ctx, spaceID)
	if err != nil {
		return
	}
	verdict := map[int64]bool{}
	for _, bid := range ids {
		b, err := s.repo.Get(ctx, bid)
		if err != nil || b == nil || b.Type != TypeBridge {
			continue
		}
		rows, err := s.store.ListOutbound(ctx, b.ID)
		if err != nil {
			continue
		}
		byAuthor := map[int64][]MapEntry{}
		for _, e := range rows {
			if e.UserID != 0 {
				byAuthor[e.UserID] = append(byAuthor[e.UserID], e)
			}
		}
		for uid, copies := range byAuthor {
			ok, seen := verdict[uid]
			if !seen {
				ok = s.copied(ctx, spaceID, uid)
				verdict[uid] = ok
			}
			if ok {
				continue
			}
			s.publishDriver(ctx, b, "BRIDGE_OPTOUT", map[string]interface{}{
				"bridge_id": id.Format(b.ID),
				"user_id":   id.Format(uid),
				"external":  externalList(copies, true),
			})
		}
	}
}

// externalList is map entries as the feed names them.
func externalList(entries []MapEntry, withMessage bool) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(entries))
	for _, e := range entries {
		m := map[string]interface{}{"external_message_id": e.ExternalMessageID, "part": e.Part}
		if withMessage {
			m["message_id"] = id.Format(e.MessageID)
		}
		out = append(out, m)
	}
	return out
}
