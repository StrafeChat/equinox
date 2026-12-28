package announcements

import (
	"context"
	"fmt"
	"time"

	"github.com/scylladb/gocqlx/v3"
)

// Follower is one row of announcement_followers: a room that follows an announcement room
// hosted here. Domain is "" for a room on this instance (TargetRoomID/TargetSpaceID name it),
// or the follower's instance, whose webhook WebhookID is (the target is that instance's
// business).
type Follower struct {
	SourceRoomID  int64     `db:"source_room_id"`
	Domain        string    `db:"domain"`
	WebhookID     int64     `db:"webhook_id"`
	ActorID       int64     `db:"actor_id"` // The follower as known on the source instance; zero on legacy rows.
	TargetRoomID  int64     `db:"target_room_id"`
	TargetSpaceID int64     `db:"target_space_id"`
	CreatedAt     time.Time `db:"created_at"`
}

// CopyRow is one row of crosspost_copies: a published copy this instance posted.
type CopyRow struct {
	Source    string `db:"source"`
	WebhookID int64  `db:"webhook_id"`
	RoomID    int64  `db:"room_id"`
	MessageID int64  `db:"message_id"`
}

// SourceKey names an original message for crosspost_copies: the instance hosting its room
// ("" here) and that instance's ids.
func SourceKey(domain string, roomID, msgID int64) string {
	return fmt.Sprintf("%s/%d/%d", domain, roomID, msgID)
}

// Repository stores who follows which announcement room and the copies made here.
type Repository interface {
	AddFollower(ctx context.Context, f *Follower) error
	RemoveFollower(ctx context.Context, sourceRoomID int64, domain string, webhookID int64) error
	ListFollowers(ctx context.Context, sourceRoomID int64) ([]Follower, error)
	ListPeerFollowers(ctx context.Context, sourceRoomID int64, domain string) ([]Follower, error)
	DeleteFollowers(ctx context.Context, sourceRoomID int64) error
	PutCopy(ctx context.Context, c *CopyRow) error
	ListCopies(ctx context.Context, source string) ([]CopyRow, error)
	DeleteCopies(ctx context.Context, source string) error
}

type repo struct{ session gocqlx.Session }

// NewRepository is the Scylla repository (migration 057).
func NewRepository(session gocqlx.Session) Repository { return &repo{session: session} }

func (r *repo) AddFollower(ctx context.Context, f *Follower) error {
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now().UTC()
	}
	return r.session.Query(`INSERT INTO announcement_followers (source_room_id, domain, webhook_id, target_room_id, target_space_id, actor_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, nil).
		WithContext(ctx).Bind(f.SourceRoomID, f.Domain, f.WebhookID, f.TargetRoomID, f.TargetSpaceID, f.ActorID, f.CreatedAt).ExecRelease()
}

func (r *repo) RemoveFollower(ctx context.Context, sourceRoomID int64, domain string, webhookID int64) error {
	return r.session.Query(`DELETE FROM announcement_followers WHERE source_room_id = ? AND domain = ? AND webhook_id = ?`, nil).
		WithContext(ctx).Bind(sourceRoomID, domain, webhookID).ExecRelease()
}

const selectFollowers = `SELECT source_room_id, domain, webhook_id, target_room_id, target_space_id, actor_id, created_at FROM announcement_followers WHERE source_room_id = ?`

func (r *repo) ListPeerFollowers(ctx context.Context, sourceRoomID int64, domain string) ([]Follower, error) {
	var out []Follower
	err := r.session.Query(selectFollowers+" AND domain = ?", nil).
		WithContext(ctx).Bind(sourceRoomID, domain).SelectRelease(&out)
	return out, err
}

func (r *repo) ListFollowers(ctx context.Context, sourceRoomID int64) ([]Follower, error) {
	var out []Follower
	err := r.session.Query(selectFollowers, nil).
		WithContext(ctx).Bind(sourceRoomID).SelectRelease(&out)
	return out, err
}

func (r *repo) DeleteFollowers(ctx context.Context, sourceRoomID int64) error {
	return r.session.Query(`DELETE FROM announcement_followers WHERE source_room_id = ?`, nil).
		WithContext(ctx).Bind(sourceRoomID).ExecRelease()
}

func (r *repo) PutCopy(ctx context.Context, c *CopyRow) error {
	return r.session.Query(`INSERT INTO crosspost_copies (source, webhook_id, room_id, message_id) VALUES (?, ?, ?, ?)`, nil).
		WithContext(ctx).Bind(c.Source, c.WebhookID, c.RoomID, c.MessageID).ExecRelease()
}

func (r *repo) ListCopies(ctx context.Context, source string) ([]CopyRow, error) {
	var out []CopyRow
	err := r.session.Query(`SELECT source, webhook_id, room_id, message_id FROM crosspost_copies WHERE source = ?`, nil).
		WithContext(ctx).Bind(source).SelectRelease(&out)
	return out, err
}

func (r *repo) DeleteCopies(ctx context.Context, source string) error {
	return r.session.Query(`DELETE FROM crosspost_copies WHERE source = ?`, nil).
		WithContext(ctx).Bind(source).ExecRelease()
}
