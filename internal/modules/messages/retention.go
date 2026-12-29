package messages

import (
	"context"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/safego"
)

// Deleting messages once they are as old as their room keeps them (rooms/retention.go has the rule).
// An expired message goes the way of one deleted by hand, with its files, its earlier versions, its
// badges and its copies on other instances. Only a space's origin does this. It works through a
// backlog slowly on purpose: every deletion is relayed to the space's other instances in the same
// queue as its new messages.
const (
	retentionEvery = 5 * time.Minute
	// retentionRound is how long a round may take, a little less than the time to the next.
	retentionRound = 4 * time.Minute
	// retentionPerSpace caps one space's deletions in a round: close to 300,000 a day.
	retentionPerSpace = 1000
	retentionBatch    = 50
	retentionPause    = 50 * time.Millisecond
	// retentionSaveEvery is how far a room's progress moves before it is saved with nothing deleted.
	retentionSaveEvery = 6 * time.Hour

	snowflakeEpochMS = 1288834974657 // bwmarrin/snowflake's default epoch
)

// firstIDAt is the smallest id a message sent at t can have.
func firstIDAt(t time.Time) int64 {
	return max(t.UnixMilli()-snowflakeEpochMS, 0) << 22
}

// StartRetention runs the deletions for the life of the process.
func (s *Service) StartRetention(ctx context.Context) {
	if s.cfg == nil || s.spaceAuth == nil {
		return
	}
	safego.Go("messages", func() {
		t := time.NewTicker(retentionEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if cluster.Claim(ctx, s.redis, s.cfg.Database.Redis.CachePrefix, "message-retention", retentionEvery) {
					round, cancel := context.WithTimeout(ctx, retentionRound)
					s.sweepRetention(round, retentionPause)
					cancel()
				}
			}
		}
	})
}

// sweepRetention goes through every space with a rule, starting anywhere, so that one with a long
// backlog does not keep the same others waiting.
func (s *Service) sweepRetention(ctx context.Context, pause time.Duration) {
	spaceIDs, err := s.rooms.ListRetentionSpaces(ctx)
	if err != nil {
		logger.Err("messages", err, map[string]any{"stage": "retention_spaces"})
		return
	}
	rand.Shuffle(len(spaceIDs), func(i, j int) { spaceIDs[i], spaceIDs[j] = spaceIDs[j], spaceIDs[i] })
	for _, spaceID := range spaceIDs {
		if ctx.Err() != nil {
			return
		}
		if err := s.sweepSpace(ctx, spaceID, pause); err != nil && ctx.Err() == nil {
			logger.Err("messages", err, map[string]any{"stage": "retention", "space_id": spaceID})
		}
	}
}

func (s *Service) sweepSpace(ctx context.Context, spaceID int64, pause time.Duration) error {
	list, err := s.spaceAuth.RetentionRooms(ctx, spaceID)
	if err != nil {
		return err
	}
	progress, err := s.rooms.RetentionProgress(ctx, spaceID)
	if err != nil {
		return err
	}
	left := retentionPerSpace
	rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
	for _, room := range list {
		p, known := progress[room.ID]
		delete(progress, room.ID)
		// Nothing was said since the last look, and nothing was set aside then.
		if known && len(p.Kept) == 0 && (room.LastMessageID == nil || *room.LastMessageID <= p.DoneID) {
			continue
		}
		if left <= 0 {
			continue
		}
		n, err := s.sweepRoom(ctx, spaceID, room.ID, p, left, pause)
		if err != nil {
			return err
		}
		left -= n
	}
	// Rooms that are gone or keep their messages again. Should one start over, it is read afresh.
	for roomID := range progress {
		if err := s.rooms.DropRetentionProgress(ctx, spaceID, roomID); err != nil {
			return err
		}
	}
	return nil
}

// sweepRoom deletes up to most of a room's expired messages, oldest first, and notes how far it got.
func (s *Service) sweepRoom(ctx context.Context, spaceID, roomID int64, p rooms.RetentionProgress, most int, pause time.Duration) (deleted int, err error) {
	saved := p.DoneID
	changed := false
	save := func() error {
		if !changed && p.DoneID-saved < int64(retentionSaveEvery/time.Millisecond)<<22 {
			return nil
		}
		// What was deleted is deleted, even if the round's time is up.
		return s.rooms.SaveRetentionProgress(context.WithoutCancel(ctx), spaceID, roomID, p)
	}
	// Pinned messages that were passed over, and may not be pinned any more.
	for _, chunk := range slices.Collect(slices.Chunk(slices.Clone(p.Kept), retentionBatch)) {
		room, before, ok, err := s.expiredBefore(ctx, roomID)
		if err != nil || !ok {
			return deleted, err
		}
		for _, msgID := range chunk {
			if msgID >= before {
				continue // the rule is longer now
			}
			gone, removed, err := s.expire(ctx, room, msgID)
			if err != nil {
				return deleted, err
			}
			if gone {
				p.Kept = slices.DeleteFunc(p.Kept, func(k int64) bool { return k == msgID })
				changed = true
			}
			if removed {
				deleted++
			}
		}
	}
	for deleted < most {
		// Read again for every batch: someone may just have turned it off.
		room, before, ok, err := s.expiredBefore(ctx, roomID)
		if err != nil {
			return deleted, err
		}
		if !ok || before-1 <= p.DoneID {
			break
		}
		batch, err := s.repo.ListOlder(ctx, roomID, p.DoneID, before, retentionBatch)
		if err != nil {
			return deleted, err
		}
		for i := range batch {
			gone, removed, err := s.expire(ctx, room, batch[i].ID)
			if err != nil {
				_ = save()
				return deleted, err
			}
			if !gone {
				p.Kept = append(p.Kept, batch[i].ID)
			}
			p.DoneID, changed = batch[i].ID, true
			if removed {
				deleted++
				time.Sleep(pause)
			}
		}
		if len(batch) < retentionBatch {
			p.DoneID = before - 1
			break
		}
	}
	return deleted, save()
}

// expiredBefore is the id a room's messages have to be older than to be deleted now; ok is false when
// it keeps everything.
func (s *Service) expiredBefore(ctx context.Context, roomID int64) (*rooms.Room, int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, false, err
	}
	room, rule, err := s.spaceAuth.RoomRetention(ctx, roomID)
	if err != nil || room == nil {
		return nil, 0, false, err
	}
	cutoff, ok := rule.Cutoff(time.Now().UTC())
	return room, firstIDAt(cutoff), ok, nil
}

// expire deletes one message unless it is pinned now. gone says it needs no other look, removed that
// it was this call that deleted it.
func (s *Service) expire(ctx context.Context, room *rooms.Room, msgID int64) (gone, removed bool, err error) {
	m, err := s.repo.GetByID(ctx, room.ID, msgID)
	if err != nil {
		return false, false, err
	}
	if m == nil || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return true, false, nil
	}
	if m.PinnedAt != nil && !m.PinnedAt.IsZero() {
		return false, false, nil
	}
	if room.LastMessageID != nil && *room.LastMessageID == msgID {
		// The newest message of a quiet room: someone may have written since the batch began.
		if room, err = s.rooms.GetByID(ctx, room.ID); err != nil || room == nil {
			return room == nil, false, err
		}
	}
	return true, true, s.removeMessage(ctx, room, room.ID, nil, m, 0, true)
}
