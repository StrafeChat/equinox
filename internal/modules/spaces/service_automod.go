package spaces

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

// A space's own automod rules (issue #87): words and links it does not want, and what happens to
// a message with one. internal/automod says what breaks a rule, messages/automod.go asks it on
// every send and edit the server can read, and this file keeps the rules and does what follows.
//
// Only those who manage the space see the rules, so no event and no space object mentions them.
// The origin keeps and applies them; a mirror has none and asks (automod.* of /spaces/manage).
// The audit log says who broke which rule with which entry, and never what they wrote.

var (
	ErrAutomodRuleNotFound = errors.New("automod rule not found")
	ErrTooManyAutomodRules = fmt.Errorf("a space can have at most %d automod rules", automod.MaxRules)
	errAutomodRaced        = errors.New("the automod rules changed meanwhile")
)

// automodFederator is the rules' half of the Federator.
type automodFederator interface {
	RemoteAutomodRules(ctx context.Context, origin string, spaceID int64, user *auth.User) ([]automod.Rule, error)
	RemotePutAutomodRule(ctx context.Context, origin string, spaceID int64, user *auth.User, rule *automod.Rule) (*automod.Rule, error)
	RemoteDeleteAutomodRule(ctx context.Context, origin string, spaceID int64, user *auth.User, ruleID string) error
}

// automodCache is each space's rules compiled, with the rev they are of.
type automodCache struct{ m sync.Map }

type cachedAutomod struct {
	rev int64
	set *automod.Set
}

// automodSet is the space's rules, ready for a message. rev is the space's own word on how new
// they should be: rules of another rev (a write is halfway, or this region has only one of the
// two rows yet) are used but not kept.
func (s *Service) automodSet(ctx context.Context, spaceID, rev int64) *automod.Set {
	if s.automod == nil || rev == 0 {
		return nil
	}
	if v, ok := s.automodSets.m.Load(spaceID); ok {
		if c := v.(cachedAutomod); c.rev == rev {
			return c.set
		}
	}
	rules, got, err := s.automod.GetAutomodRules(ctx, spaceID)
	if err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "stage": "automod_rules"})
		return nil
	}
	set := automod.Compile(rules)
	if got == rev {
		s.automodSets.m.Store(spaceID, cachedAutomod{rev, set})
	}
	return set
}

func (s *Service) assertCanManageAutomod(ctx context.Context, actorID, spaceID int64) (int64, error) {
	base, err := s.SpacePermissionBase(ctx, actorID, spaceID)
	if err != nil {
		return 0, err
	}
	if !permissions.Has(base, permissions.PermManageSpace) {
		return 0, ErrMissingPerm
	}
	return base, nil
}

// AutomodRules is a space's rules. Requires Manage Space.
func (s *Service) AutomodRules(ctx context.Context, actorID, spaceID int64) ([]automod.Rule, error) {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemoteAutomodRules(ctx, origin, spaceID, actor)
	}
	if _, err := s.assertCanManageAutomod(ctx, actorID, spaceID); err != nil {
		return nil, err
	}
	rules, _, err := s.automod.GetAutomodRules(ctx, spaceID)
	return rules, err
}

// PutAutomodRule adds a rule, or replaces the one with its id. Requires Manage Space, and Time
// Out Members to have the rule time people out: a rule must not do for its author what they may
// not do themselves.
func (s *Service) PutAutomodRule(ctx context.Context, actorID, spaceID int64, rule automod.Rule) (*automod.Rule, error) {
	if err := rule.Clean(); err != nil {
		return nil, err
	}
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return nil, err
	} else if origin != "" {
		return s.fed.RemotePutAutomodRule(ctx, origin, spaceID, actor, &rule)
	}
	base, err := s.assertCanManageAutomod(ctx, actorID, spaceID)
	if err != nil {
		return nil, err
	}
	var old *automod.Rule
	asked := rule.ID
	err = s.changeAutomodRules(ctx, spaceID, func(rules []automod.Rule) ([]automod.Rule, error) {
		i := -1
		old = nil
		if asked != "" {
			if i = slices.IndexFunc(rules, func(r automod.Rule) bool { return r.ID == asked }); i < 0 {
				return nil, ErrAutomodRuleNotFound
			}
			was := rules[i]
			old = &was
		} else if len(rules) >= automod.MaxRules {
			return nil, ErrTooManyAutomodRules
		}
		if rule.Action == automod.ActionTimeout && !permissions.Has(base, permissions.PermTimeoutMembers) &&
			(old == nil || old.Action != rule.Action || old.Timeout != rule.Timeout) {
			return nil, ErrMissingPerm
		}
		if err := s.cleanExemptions(ctx, actorID, spaceID, &rule, old); err != nil {
			return nil, err
		}
		if old == nil {
			rule.ID = id.Format(id.Next())
			return append(rules, rule), nil
		}
		rules[i] = rule
		return rules, nil
	})
	if err != nil {
		return nil, err
	}
	action := AuditAutomodRuleUpdate
	was := automod.Rule{}
	if old == nil {
		action = AuditAutomodRuleCreate
	} else {
		was = *old
	}
	changes := map[string]change{}
	diff(changes, "enabled", was.Enabled, rule.Enabled)
	diff(changes, "action", was.Action, rule.Action)
	diff(changes, "timeout", was.Timeout, rule.Timeout)
	diff(changes, "notice", was.Notice, rule.Notice)
	if !slices.Equal(was.Entries, rule.Entries) || was.AllowOnly != rule.AllowOnly {
		changes["entries"] = change{Old: len(was.Entries), New: len(rule.Entries)}
	}
	if !slices.Equal(was.ExemptRoles, rule.ExemptRoles) || !slices.Equal(was.ExemptRooms, rule.ExemptRooms) {
		changes["exempt"] = change{Old: len(was.ExemptRoles) + len(was.ExemptRooms), New: len(rule.ExemptRoles) + len(rule.ExemptRooms)}
	}
	if len(changes) == 0 && was.Name == rule.Name {
		return &rule, nil
	}
	name := change{New: rule.Name}
	if old != nil && old.Name != rule.Name {
		name.Old = old.Name
	}
	changes["name"] = name // always: a rule that is gone could not be named otherwise
	s.audit(ctx, spaceID, actorID, action, rule.ID, changes, "")
	return &rule, nil
}

// DeleteAutomodRule. Requires Manage Space.
func (s *Service) DeleteAutomodRule(ctx context.Context, actorID, spaceID int64, ruleID string) error {
	if origin, actor, err := s.remoteSpace(ctx, actorID, spaceID); err != nil {
		return err
	} else if origin != "" {
		return s.fed.RemoteDeleteAutomodRule(ctx, origin, spaceID, actor, ruleID)
	}
	if _, err := s.assertCanManageAutomod(ctx, actorID, spaceID); err != nil {
		return err
	}
	var name string
	err := s.changeAutomodRules(ctx, spaceID, func(rules []automod.Rule) ([]automod.Rule, error) {
		i := slices.IndexFunc(rules, func(r automod.Rule) bool { return r.ID == ruleID })
		if i < 0 {
			return nil, ErrAutomodRuleNotFound
		}
		name = rules[i].Name
		return slices.Delete(rules, i, i+1), nil
	})
	if err != nil {
		return err
	}
	s.audit(ctx, spaceID, actorID, AuditAutomodRuleDelete, ruleID, map[string]change{"name": {Old: name}}, "")
	return nil
}

// changeAutomodRules writes what f makes of the rules, starting over when somebody else wrote
// first. The space's own row follows, which is what tells every process to read them again.
func (s *Service) changeAutomodRules(ctx context.Context, spaceID int64, f func([]automod.Rule) ([]automod.Rule, error)) error {
	for range 5 {
		rules, was, err := s.automod.GetAutomodRules(ctx, spaceID)
		if err != nil {
			return err
		}
		if rules, err = f(rules); err != nil {
			return err
		}
		rev := id.Next()
		ok, err := s.automod.PutAutomodRules(ctx, spaceID, was, rev, rules)
		if err != nil {
			return err
		}
		if ok {
			return s.repo.UpdateSpaceFields(ctx, spaceID, map[string]any{"automod_rules_rev": rev})
		}
	}
	return errAutomodRaced
}

// cleanExemptions keeps the roles and rooms that are the space's. Rooms the actor cannot see stay
// as they were: they could not have been shown to them.
func (s *Service) cleanExemptions(ctx context.Context, actorID, spaceID int64, rule, old *automod.Rule) error {
	if len(rule.ExemptRoles) == 0 && len(rule.ExemptRooms) == 0 && (old == nil || len(old.ExemptRooms) == 0) {
		rule.ExemptRoles, rule.ExemptRooms = nil, nil
		return nil
	}
	v, err := s.viewer(ctx, actorID, spaceID)
	if err != nil {
		return err
	}
	rule.ExemptRoles = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(rule.ExemptRoles))), func(raw string) bool {
		rid, err := id.Parse(raw)
		return err != nil || rid == v.snap.EveryoneRoleID || findRole(v.snap.Roles, rid) == nil
	})
	sees := map[string]bool{}
	for rid, tag := range s.RoomTags(ctx, spaceID, slices.Collect(maps.Keys(v.snap.Meta))) {
		sees[tag] = v.sees(rid)
	}
	keep := slices.DeleteFunc(slices.Clone(rule.ExemptRooms), func(tag string) bool { return !sees[tag] })
	if old != nil {
		for _, tag := range old.ExemptRooms {
			if visible, known := sees[tag]; known && !visible {
				keep = append(keep, tag)
			}
		}
	}
	slices.Sort(keep)
	rule.ExemptRooms = slices.Compact(keep)
	if len(rule.ExemptRooms) > automod.MaxExempt {
		return &automod.RuleError{Problem: fmt.Sprintf("a rule can exempt up to %d roles and as many rooms", automod.MaxExempt)}
	}
	return nil
}

// VisibleRoomTags is the tag of every room of a space the person can see, by its id here.
func (s *Service) VisibleRoomTags(ctx context.Context, actorID, spaceID int64) (map[int64]string, error) {
	v, err := s.viewer(ctx, actorID, spaceID)
	if err != nil {
		return nil, err
	}
	ids := slices.DeleteFunc(slices.Collect(maps.Keys(v.snap.Meta)), func(rid int64) bool { return !v.sees(rid) })
	return s.RoomTags(ctx, spaceID, ids), nil
}

// automodLogEvery is how often one person breaking one rule in one way is logged again: somebody
// trying the same word forty times is one thing to know.
const automodLogEvery = time.Minute

// AutomodHit does what follows a broken rule beyond refusing the message, and says until when
// the person is timed out for it (zero: they are not). puppet names a bridged person, who has no
// account to time out; userID is then their id at the bridge.
func (s *Service) AutomodHit(ctx context.Context, spaceID, roomID, userID int64, puppet string, hit *automod.Hit) time.Time {
	changes := map[string]change{
		"rule": {New: hit.Rule.Name}, "match": {New: hit.Found}, "room_id": {New: id.Format(roomID)},
	}
	target, action := id.Format(userID), AuditAutomodBlock
	if puppet != "" {
		target = ""
		changes["puppet"] = change{New: puppet}
	}
	if hit.Rule.Action == automod.ActionWarn {
		action = AuditAutomodWarn
	} else if hit.Rule.Action == automod.ActionTimeout && puppet == "" {
		until, err := s.automodTimeout(ctx, spaceID, userID, hit.Rule)
		if err == nil {
			changes["until"] = change{New: until}
			s.audit(ctx, spaceID, 0, AuditAutomodTimeout, target, changes, "")
			return until
		}
		// The message is refused all the same, and logged as that.
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "stage": "automod_timeout"})
	}
	if s.redis != nil {
		key := "automod:log:" + strconv.FormatInt(spaceID, 10) + ":" + strconv.FormatInt(userID, 10) + ":" + hit.Rule.ID + ":" + action
		if first, err := s.redis.SetNX(ctx, key, 1, automodLogEvery).Result(); err == nil && !first {
			return time.Time{}
		}
	}
	s.audit(ctx, spaceID, 0, action, target, changes, "")
	return time.Time{}
}

// automodTimeout is TimeOutMember with nobody behind it. Whoever may manage messages is never
// held to automod, so neither the owner nor an administrator comes here.
func (s *Service) automodTimeout(ctx context.Context, spaceID, userID int64, rule *automod.Rule) (time.Time, error) {
	was, err := s.TimedOutUntil(ctx, spaceID, userID)
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	until := now.Add(time.Duration(rule.Timeout) * time.Second)
	if was.After(until) {
		return was, nil // two messages at once
	}
	t := &Timeout{SpaceID: spaceID, UserID: userID, Until: until, Reason: rule.Name, CreatedAt: now}
	if err := s.timeouts.PutTimeout(ctx, t); err != nil {
		return time.Time{}, err
	}
	s.timeoutChanged(ctx, t)
	return until, nil
}
