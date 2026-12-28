package federation

import (
	"context"
	"encoding/json"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// A space's own automod rules across instances (spaces/service_automod.go): its origin keeps and
// applies them, and a mirror's managers read and write them there, through automod.* of
// /spaces/manage. A mirror stores none. Role ids are the origin's everywhere; rooms travel as
// tags, so a mirror learns nothing of a room it was not told about.

// manageAutomod is automod.put (Rule, without an id for a new one) and automod.delete (ID).
type manageAutomod struct {
	Rule *automod.Rule `json:"rule,omitempty"`
	ID   string        `json:"id,omitempty"`
}

type manageAutomodRules struct {
	Rules []automod.Rule `json:"rules"`
}

func (s *Service) runAutomodOp(ctx context.Context, op string, actor *auth.User, spaceID int64, params json.RawMessage) (any, error) {
	if op == "automod.list" {
		rules, err := s.spaceSvc.AutomodRules(ctx, actor.ID, spaceID)
		if err != nil {
			return nil, err
		}
		return manageAutomodRules{Rules: rules}, nil
	}
	var p manageAutomod
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	switch op {
	case "automod.put":
		if p.Rule == nil {
			return nil, errBadParams
		}
		saved, err := s.spaceSvc.PutAutomodRule(ctx, actor.ID, spaceID, *p.Rule)
		if err != nil {
			return nil, err
		}
		return manageAutomod{Rule: saved}, nil
	case "automod.delete":
		return nil, s.spaceSvc.DeleteAutomodRule(ctx, actor.ID, spaceID, p.ID)
	}
	return nil, errUnknownAction
}

func (s *Service) askAutomod(ctx context.Context, origin string, spaceID int64, user *auth.User, op string, params, result any) error {
	err := s.manage(ctx, origin, spaceID, user, op, params, result)
	if isUnknownAction(err) {
		return spaces.ErrOriginLacksOperation
	}
	return err
}

func (s *Service) RemoteAutomodRules(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]automod.Rule, error) {
	var res manageAutomodRules
	err := s.askAutomod(ctx, origin, spaceID, user, "automod.list", nil, &res)
	return res.Rules, err
}

func (s *Service) RemotePutAutomodRule(ctx context.Context, origin string, spaceID int64, user *auth.User, rule *automod.Rule) (*automod.Rule, error) {
	var res manageAutomod
	if err := s.askAutomod(ctx, origin, spaceID, user, "automod.put", manageAutomod{Rule: rule}, &res); err != nil {
		return nil, err
	}
	if res.Rule == nil {
		return nil, spaces.ErrOriginUnavailable
	}
	return res.Rule, nil
}

func (s *Service) RemoteDeleteAutomodRule(ctx context.Context, origin string, spaceID int64, user *auth.User, ruleID string) error {
	return s.askAutomod(ctx, origin, spaceID, user, "automod.delete", manageAutomod{ID: ruleID}, nil)
}

// warned puts the origin's warning on this instance's copy of the message, for the answer to its
// sender.
func warned(m *messages.Message, reply MessageEvent) *messages.Message {
	w := reply.AutomodWarning
	if m == nil || w == nil || len(w.Rule) > maxRefusalField || utf8.RuneCountInString(w.Notice) > automod.MaxNoticeRunes {
		return m
	}
	m.AutomodWarning = w
	return m
}
