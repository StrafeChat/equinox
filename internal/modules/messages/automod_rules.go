package messages

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// The space's own rules on words and links (spaces/service_automod.go), beside the fixed ones of
// automod.go. They judge what a message says before it is written, so only where the server can
// read it, and spaces decides what follows: AutomodHit logs it and times the sender out.

// automodActor is that half of the spaces service.
type automodActor interface {
	AutomodHit(ctx context.Context, spaceID, roomID, userID int64, puppet string, hit *automod.Hit) time.Time
}

// AutomodWarning is what the sender alone is told of a message that broke a rule and was sent.
// Rule is AutomodRuleWords or AutomodRuleLinks, Notice the space's own words. Which entry it was
// they are not told, nor what the rule is called.
type AutomodWarning struct {
	Rule   string `json:"rule"`
	Notice string `json:"notice,omitempty"`
}

// automodHit is the rule of the space a text breaks, or nil.
func (s *Service) automodHit(room *rooms.Room, p *spaces.SendPolicy, text string) *automod.Hit {
	if p == nil || p.Rules.Empty() || strings.TrimSpace(text) == "" {
		return nil
	}
	in := automod.Input{Text: text, Rooms: []string{spaces.RoomTag(id.Format(room.ID))}, Own: s.ownHosts()}
	if room.Type == rooms.TypeThread && room.ParentID != nil {
		in.Rooms = append(in.Rooms, spaces.RoomTag(id.Format(*room.ParentID)))
	}
	for _, rid := range p.RoleIDs {
		in.Roles = append(in.Roles, id.Format(rid))
	}
	return p.Rules.Check(in)
}

// refuseAutomod refuses a message that broke a rule, unless the rule only warns.
func (s *Service) refuseAutomod(ctx context.Context, room *rooms.Room, userID int64, puppet string, hit *automod.Hit) error {
	if !hit.Refuses() {
		return nil
	}
	e := &AutomodError{Rule: hit.Rule.Kind, Notice: hit.Rule.Notice}
	if a, ok := s.spaceAuth.(automodActor); ok {
		e.Until = a.AutomodHit(ctx, *room.SpaceID, room.ID, userID, puppet, hit)
	}
	return e
}

// warnAutomod logs a rule that only warns, once the message is written, and leaves the sender's
// warning on it.
func (s *Service) warnAutomod(ctx context.Context, room *rooms.Room, m *Message, hit *automod.Hit) {
	if hit == nil {
		return
	}
	m.AutomodWarning = &AutomodWarning{Rule: hit.Rule.Kind, Notice: hit.Rule.Notice}
	if a, ok := s.spaceAuth.(automodActor); ok {
		a.AutomodHit(ctx, *room.SpaceID, room.ID, m.SenderID, "", hit)
	}
}

// ownHosts are the names this instance goes by: a rule that allows only some links still allows
// one to a message, an invite or a file here.
func (s *Service) ownHosts() []string {
	if s.cfg == nil {
		return nil
	}
	var out []string
	for _, raw := range []string{s.cfg.App.WebURL, s.cfg.Federation.PublicURL, s.cfg.Nebula.PublicURL, "https://" + s.cfg.Federation.Domain} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			out = append(out, strings.ToLower(u.Hostname()))
		}
	}
	return out
}
