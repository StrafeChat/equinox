package spaces

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/cluster"
)

// MirrorEventAbsence records only ordering information, never the contents of
// an event that the origin has withdrawn. Zero revision means an older origin
// sent an ambiguous id-only removal; only a subsequent snapshot can undo it.
type MirrorEventAbsence struct {
	Revision time.Time // origin's updated_at when access was withdrawn
	Observed time.Time // this instance's receipt time, for snapshot ordering
	Final    bool      // the origin deleted the event; its id is never reused
}

func (r *repo) WithMirrorEvent(ctx context.Context, spaceID, eventID int64, write func(context.Context, *SpaceEvent, *MirrorEventAbsence) error) error {
	key := "mirror-event:" + strconv.FormatInt(spaceID, 10) + ":" + strconv.FormatInt(eventID, 10)
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, key)
	if err != nil {
		return err
	}
	defer release()
	current, err := scanEvent(r.eventQuery(ctx, spaceID, eventID).Consistency(gocql.Quorum))
	if err != nil {
		return err
	}
	var mark MirrorEventAbsence
	var rev int64
	err = r.cql(ctx, "SELECT revision_ms, observed_at, terminal FROM mirror_event_absences WHERE space_id = ? AND event_id = ?", spaceID, eventID).
		Consistency(gocql.Quorum).Scan(&rev, &mark.Observed, &mark.Final)
	if errors.Is(err, gocql.ErrNotFound) {
		return write(ctx, current, nil)
	}
	if err != nil {
		return err
	}
	if rev != 0 {
		mark.Revision = time.UnixMilli(rev).UTC()
	}
	return write(ctx, current, &mark)
}

func (r *repo) SetMirrorEventAbsence(ctx context.Context, spaceID, eventID int64, mark *MirrorEventAbsence) error {
	if mark == nil {
		return r.cql(ctx, "DELETE FROM mirror_event_absences WHERE space_id = ? AND event_id = ?", spaceID, eventID).
			Consistency(gocql.Quorum).Exec()
	}
	var rev int64
	if !mark.Revision.IsZero() {
		rev = mark.Revision.UnixMilli()
	}
	return r.cql(ctx, "INSERT INTO mirror_event_absences (space_id, event_id, revision_ms, observed_at, terminal) VALUES (?, ?, ?, ?, ?)",
		spaceID, eventID, rev, mark.Observed, mark.Final).Consistency(gocql.Quorum).Exec()
}

func (r *repo) DeleteMirrorEventAbsences(ctx context.Context, spaceID int64) error {
	// A temporarily withdrawn event can still have local answers/reminders.
	// On eviction of the entire mirror, discard those and their user indices.
	iter := r.cql(ctx, "SELECT event_id FROM mirror_event_absences WHERE space_id = ?", spaceID).Consistency(gocql.Quorum).Iter()
	var id int64
	for iter.Scan(&id) {
		if err := r.DeleteEventAnswers(ctx, spaceID, id); err != nil {
			_ = iter.Close()
			return err
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}
	return r.cql(ctx, "DELETE FROM mirror_event_absences WHERE space_id = ?", spaceID).Consistency(gocql.Quorum).Exec()
}

// HideMirrorEvent removes all event content but not the local people's answers.
// A room move does not cancel those answers at the origin.
func (r *repo) HideMirrorEvent(ctx context.Context, spaceID, eventID int64) error {
	_, err := r.cql(ctx, "DELETE FROM space_events WHERE space_id = ? AND id = ? IF EXISTS", spaceID, eventID).Consistency(gocql.Quorum).MapScanCAS(map[string]any{})
	return err
}
