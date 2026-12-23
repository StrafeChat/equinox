package relationships

import (
	"context"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// An ignore is private and one-way. It sits beside whatever relationship the two have (a
// friend can be ignored) and changes none of it: nothing the ignored person does is refused,
// and neither they nor their home instance is ever told. What it does change - collapsed
// messages, no notification, no mention badge - happens on the ignorer's side only, so an
// ignored person on another instance needs no relay.

// Ignore adds targetID to the actor's ignore set and tells the actor's own devices.
func (s *Service) Ignore(ctx context.Context, actorID, targetID int64) error {
	return s.setIgnored(ctx, actorID, targetID, true)
}

// Unignore removes targetID from the actor's ignore set and tells the actor's own devices.
func (s *Service) Unignore(ctx context.Context, actorID, targetID int64) error {
	return s.setIgnored(ctx, actorID, targetID, false)
}

func (s *Service) setIgnored(ctx context.Context, actorID, targetID int64, ignored bool) error {
	if actorID == targetID {
		return ErrSelfRequest
	}
	actor, err := s.user.GetByID(ctx, actorID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrUserNotFound
	}
	if actor.IgnoresUser(targetID) == ignored {
		return nil
	}
	target, err := s.user.GetByID(ctx, targetID)
	if err != nil {
		return err
	}
	if ignored {
		if target == nil || target.IsDeleted() {
			return ErrUserNotFound
		}
		err = s.user.UpdateIgnores(ctx, actorID, []int64{targetID}, nil)
	} else {
		err = s.user.UpdateIgnores(ctx, actorID, nil, []int64{targetID})
	}
	if err != nil {
		return err
	}
	return s.publishIgnored(ctx, actor, target, targetID, ignored)
}

// publishIgnored re-sends the actor's entry for target with its new user_ignored, or removes
// the entry when the ignore was all there was to it.
func (s *Service) publishIgnored(ctx context.Context, actor, target *auth.User, targetID int64, ignored bool) error {
	relType, err := s.typeOf(ctx, actor, targetID)
	if err != nil {
		return err
	}
	if target == nil || (!ignored && relType == TypeNone) {
		stargate.PublishToUser(ctx, s.redis, actor.ID, "RELATIONSHIP_REMOVE", map[string]interface{}{"id": id.Format(targetID)}, s.cfg.Stargate.Region)
		return nil
	}
	payload := relationshipAddPayload(ctx, target, relType)
	payload["user_ignored"] = ignored
	if relType == TypeFriend {
		if nicks, err := s.repo.GetNicknames(ctx, actor.ID, []int64{targetID}); err == nil && nicks[targetID] != "" {
			payload["nickname"] = nicks[targetID]
		}
	}
	stargate.PublishToUser(ctx, s.redis, actor.ID, "RELATIONSHIP_ADD", payload, s.cfg.Stargate.Region)
	return nil
}

// typeOf is the relationship actor has with otherID, as ListRelationships would list it.
func (s *Service) typeOf(ctx context.Context, actor *auth.User, otherID int64) (int, error) {
	if isFriend(actor, otherID) {
		return TypeFriend, nil
	}
	for _, blocked := range actor.Blocks {
		if blocked == otherID {
			return TypeBlocked, nil
		}
	}
	if in, err := s.repo.HasRequest(ctx, otherID, actor.ID); err != nil {
		return TypeNone, err
	} else if in {
		return TypeIncomingRequest, nil
	}
	if out, err := s.repo.HasRequest(ctx, actor.ID, otherID); err != nil {
		return TypeNone, err
	} else if out {
		return TypeOutgoingRequest, nil
	}
	return TypeNone, nil
}
