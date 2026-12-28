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
	roomID   int64
	domain   string
	originID int64
}

func (k messageKey) mapping(localID int64) *MessageMapping {
	return &MessageMapping{RoomID: k.roomID, MessageID: localID, OriginDomain: k.domain, OriginMessageID: k.originID}
}

func (r *repo) beginMessageWrite(ctx context.Context, k messageKey) (context.Context, func(), error) {
	// The old reverse mapping is global to an origin, so serialize even two rooms
	// claiming the same id. The deletion itself remains scoped to its actual room.
	return cluster.BeginListWrite(messages.WithFederatedCopyWrite(ctx), r.session, fmt.Sprintf("federation:message:%s:%d", k.domain, k.originID))
}

func (r *repo) hasMessageDeletion(ctx context.Context, k messageKey) (bool, error) {
	var n int64
	q := r.session.Session.Query("SELECT origin_message_id FROM federated_message_deletions WHERE room_id = ? AND origin_domain = ? AND origin_message_id = ?", k.roomID, k.domain, k.originID).WithContext(ctx).Consistency(gocql.Quorum)
	defer q.Release()
	err := q.Scan(&n)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (r *repo) rememberMessageDeletion(ctx context.Context, k messageKey) error {
	q := r.session.Session.Query("INSERT INTO federated_message_deletions (room_id, origin_domain, origin_message_id) VALUES (?, ?, ?)", k.roomID, k.domain, k.originID).WithContext(ctx).Consistency(gocql.Quorum)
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
		if m == nil || m.RoomID != k.roomID {
			return nil
		}
		localID = m.MessageID
	}
	return s.msgSvc.DeleteFederated(ctx, k.roomID, localID)
}

func relayMessageKey(sc *roomScope, from string, ref MessageRef) (messageKey, error) {
	n, err := id.Parse(ref.OriginMessageID)
	if err != nil || n <= 0 {
		return messageKey{}, ErrInvalidFID
	}
	if from == "" || ref.OriginDomain != from {
		return messageKey{}, ErrPeerNotAllowed
	}
	return messageKey{roomID: sc.room.ID, domain: from, originID: n}, nil
}
