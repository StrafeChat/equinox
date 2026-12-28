package spaces

import (
	"context"
	"errors"
	"time"

	"github.com/gocql/gocql"
)

// TimeoutStore keeps who is timed out where. A row whose time is over is never returned.
type TimeoutStore interface {
	PutTimeout(ctx context.Context, t *Timeout) error
	GetTimeout(ctx context.Context, spaceID, userID int64) (*Timeout, error)
	ListTimeouts(ctx context.Context, spaceID int64) ([]Timeout, error)
	DeleteTimeout(ctx context.Context, spaceID, userID int64) error
}

// expiryMargin is how long a row stays stored after it stopped counting, so that a node whose
// clock is ahead does not end it early.
const expiryMargin = time.Hour

// ttlUntil is the TTL, in seconds, of a row that counts until then.
func ttlUntil(until time.Time) int {
	return max(1, int((time.Until(until) + expiryMargin).Seconds()))
}

func (r *repo) PutTimeout(ctx context.Context, t *Timeout) error {
	return r.cql(ctx, "INSERT INTO space_timeouts (space_id, user_id, until, by_id, reason, created_at) VALUES (?, ?, ?, ?, ?, ?) USING TTL ?",
		t.SpaceID, t.UserID, t.Until, t.ByID, t.Reason, t.CreatedAt, ttlUntil(t.Until)).Exec()
}

func (r *repo) GetTimeout(ctx context.Context, spaceID, userID int64) (*Timeout, error) {
	t := Timeout{SpaceID: spaceID, UserID: userID}
	err := r.cql(ctx, "SELECT until, by_id, reason, created_at FROM space_timeouts WHERE space_id = ? AND user_id = ?", spaceID, userID).
		Scan(&t.Until, &t.ByID, &t.Reason, &t.CreatedAt)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && !t.Until.After(time.Now())) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (r *repo) ListTimeouts(ctx context.Context, spaceID int64) ([]Timeout, error) {
	iter := r.cql(ctx, "SELECT user_id, until, by_id, reason, created_at FROM space_timeouts WHERE space_id = ?", spaceID).Iter()
	var out []Timeout
	now := time.Now()
	t := Timeout{SpaceID: spaceID}
	for iter.Scan(&t.UserID, &t.Until, &t.ByID, &t.Reason, &t.CreatedAt) {
		if t.Until.After(now) {
			out = append(out, t)
		}
	}
	return out, iter.Close()
}

func (r *repo) DeleteTimeout(ctx context.Context, spaceID, userID int64) error {
	return r.cql(ctx, "DELETE FROM space_timeouts WHERE space_id = ? AND user_id = ?", spaceID, userID).Exec()
}
