package federation

import (
	"context"
	"errors"
	"fmt"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/gocql/gocql"
)

// Identical origin message ids in different rooms (or on different instances)
// do not denote the same deletion. The positive marker contains no message data.
type messageKey struct {
	roomDomain string
	roomID     int64 // origin room ID, stable across removing and rejoining a mirror
	domain     string
	originID   int64
}

func (sc *roomScope) messageKey(domain string, originID int64) messageKey {
	return messageKey{sc.mapping.OriginDomain, sc.mapping.OriginRoomID, domain, originID}
}

func (k messageKey) mapping(roomID, localID int64) *MessageMapping {
	return &MessageMapping{RoomID: roomID, MessageID: localID, OriginDomain: k.domain, OriginMessageID: k.originID}
}

// A channel uses the origin's message id directly. When a space is remirrored
// into a fresh local room, its old reverse mapping may outlive that room.
// In that case only write the new room's forward reference. Never transfer an
// unproven origin mapping (including a PM's allocated id) to a different room.
func (s *Service) copyMapping(ctx context.Context, sc *roomScope, k messageKey) (*MessageMapping, func(context.Context, *MessageMapping) error, error) {
	m, err := s.repo.GetMessageByOrigin(ctx, k.domain, k.originID)
	if err != nil || m == nil || m.RoomID == sc.room.ID {
		return m, s.repo.PutMessageMapping, err
	}
	if sc.spaceID != 0 && m.MessageID == k.originID {
		old, err := s.repo.GetRoomMapping(ctx, m.RoomID)
		if err != nil {
			return nil, nil, err
		}
		if old == nil || (old.OriginDomain == k.roomDomain && old.OriginRoomID == k.roomID) {
			return nil, s.repo.putForwardMessageMapping, nil
		}
	}
	return nil, nil, ErrInvalidFID
}

func (r *repo) beginMessageWrite(ctx context.Context, k messageKey) (context.Context, func(), error) {
	// The old reverse mapping is global to an origin, so serialize even two rooms
	// claiming the same id. The deletion itself remains scoped to its actual room.
	return cluster.BeginListWrite(messages.WithFederatedCopyWrite(ctx), r.session, fmt.Sprintf("federation:message:%s:%d", k.domain, k.originID))
}

func (r *repo) hasMessageDeletion(ctx context.Context, k messageKey) (bool, error) {
	var n int64
	q := r.session.Session.Query("SELECT origin_message_id FROM federated_message_deletions WHERE origin_room_domain = ? AND origin_room_id = ? AND origin_domain = ? AND origin_message_id = ?", k.roomDomain, k.roomID, k.domain, k.originID).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	err := q.Scan(&n)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (r *repo) rememberMessageDeletion(ctx context.Context, k messageKey) error {
	q := r.session.Session.Query("INSERT INTO federated_message_deletions (origin_room_domain, origin_room_id, origin_domain, origin_message_id) VALUES (?, ?, ?, ?)", k.roomDomain, k.roomID, k.domain, k.originID).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	return q.Exec()
}

func (s *Service) checkMessageDeletion(ctx context.Context, k messageKey) error {
	gone, err := s.repo.hasMessageDeletion(ctx, k)
	if err != nil {
		return err // storage failure is not permission to re-create a message
	}
	if gone {
		return messages.ErrMessageNotFound
	}
	return nil
}

// deleteMessageCopy runs only after the peer/room authority has been checked.
// A missing PM mapping means the create has not arrived yet, not "ignore delete".
// On retry always finish scrubbing: the process may have failed after the marker.
func (s *Service) deleteMessageCopy(ctx context.Context, sc *roomScope, k messageKey) error {
	ctx, release, err := s.repo.beginMessageWrite(ctx, k)
	if err != nil {
		return err
	}
	defer release()
	if err := s.repo.rememberMessageDeletion(ctx, k); err != nil {
		return err
	}
	localID := k.originID
	if sc.spaceID == 0 {
		m, err := s.repo.GetMessageByOrigin(ctx, k.domain, k.originID)
		if err != nil {
			return err
		}
		if m == nil || m.RoomID != sc.room.ID {
			return nil
		}
		localID = m.MessageID
	}
	return s.msgSvc.DeleteFederated(ctx, sc.room.ID, localID)
}

func relayMessageKey(sc *roomScope, from string, ref MessageRef) (messageKey, error) {
	n, err := id.Parse(ref.OriginMessageID)
	if err != nil || n <= 0 {
		return messageKey{}, ErrInvalidFID
	}
	if from == "" || ref.OriginDomain != from {
		return messageKey{}, ErrPeerNotAllowed
	}
	return sc.messageKey(from, n), nil
}
