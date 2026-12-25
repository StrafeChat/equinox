package webhooks

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

var webhooksTable = table.New(table.Metadata{
	Name: "webhooks",
	Columns: []string{"id", "type", "space_id", "room_id", "name", "avatar", "token_hash", "creator_id", "application_id",
		"mass_mentions", "platform", "platform_name", "remote", "driver", "settings", "state", "state_reason",
		"created_at", "updated_at", "last_used_at", "source_space_id", "source_room_id", "source_domain"},
	PartKey: []string{"id"},
})

// Repository stores webhooks and their three lookups (by room, by space, by application).
type Repository interface {
	// WithWebhookWrite serializes changes to room and space membership.
	WithWebhookWrite(ctx context.Context, spaceID int64, write func(context.Context, []webhookSlot) error) error
	Create(ctx context.Context, w *Webhook) error
	Get(ctx context.Context, id int64) (*Webhook, error)
	ListByRoom(ctx context.Context, roomID int64) ([]Webhook, error)
	ListBySpace(ctx context.Context, spaceID int64) ([]Webhook, error)
	// ListByApplication is the ids of every webhook and bridge an application's bot made, in
	// any space.
	ListByApplication(ctx context.Context, appID int64) ([]int64, error)
	CountByRoom(ctx context.Context, roomID int64) (int, error)
	CountBySpace(ctx context.Context, spaceID int64) (int, error)
	// Update writes the named mutable columns of the row (Col*; ColState is state and
	// state_reason together) and updated_at, nothing else: a request writes only what it
	// changed, so one that loaded the row before another wrote it (a token reset, a pause)
	// cannot put the old value back. Never its room (Move).
	Update(ctx context.Context, w *Webhook, cols ...string) error
	// Move puts the webhook in another room of its space.
	Move(ctx context.Context, w *Webhook, fromRoomID int64, cols ...string) error
	Delete(ctx context.Context, w *Webhook) error
	TouchLastUsed(ctx context.Context, id int64, at time.Time) error
}

type repo struct{ session gocqlx.Session }

// NewRepository is the Scylla repository.
func NewRepository(session gocqlx.Session) Repository { return &repo{session: session} }

// The space index includes every kind of webhook, without tokens or profiles.
type webhookSlot struct {
	id, roomID int64
	kind       int
}

func (r *repo) WithWebhookWrite(ctx context.Context, spaceID int64, write func(context.Context, []webhookSlot) error) error {
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, "webhooks:"+strconv.FormatInt(spaceID, 10))
	if err != nil {
		return err
	}
	defer release()
	iter := r.session.Session.Query("SELECT id,room_id,type FROM webhooks_by_space WHERE space_id = ?", spaceID).WithContext(ctx).Consistency(gocql.Quorum).Iter()
	var slots []webhookSlot
	var row webhookSlot
	for iter.Scan(&row.id, &row.roomID, &row.kind) {
		slots = append(slots, row)
	}
	if err := iter.Close(); err != nil {
		return err
	}
	return write(ctx, slots)
}

func (r *repo) Create(ctx context.Context, w *Webhook) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.SetConsistency(gocql.Quorum)
	stmt, _ := webhooksTable.Insert()
	b.Query(stmt, w.ID, w.Type, w.SpaceID, w.RoomID, w.Name, w.Avatar, w.TokenHash, w.CreatorID, w.ApplicationID,
		w.MassMentions, w.Platform, w.PlatformName, w.Remote, w.Driver, w.Settings, w.State, w.StateReason,
		w.CreatedAt, w.UpdatedAt, w.LastUsedAt, w.SourceSpaceID, w.SourceRoomID, w.SourceDomain)
	b.Query("INSERT INTO webhooks_by_room (room_id, id, type) VALUES (?, ?, ?)", w.RoomID, w.ID, w.Type)
	b.Query("INSERT INTO webhooks_by_space (space_id, id, room_id, type) VALUES (?, ?, ?, ?)", w.SpaceID, w.ID, w.RoomID, w.Type)
	if w.ApplicationID != nil {
		b.Query("INSERT INTO webhooks_by_application (application_id, id) VALUES (?, ?)", *w.ApplicationID, w.ID)
	}
	return r.session.ExecuteBatch(b)
}

func (r *repo) Get(ctx context.Context, id int64) (*Webhook, error) {
	var w Webhook
	stmt, names := webhooksTable.Get()
	if err := r.session.Query(stmt, names).WithContext(ctx).Bind(id).GetRelease(&w); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	// An UPDATE that raced a delete leaves a partial row (Cassandra's UPDATE is an upsert);
	// with no type it is not a webhook.
	if w.Type == 0 {
		return nil, nil
	}
	return &w, nil
}

func (r *repo) ids(ctx context.Context, stmt string, key int64) ([]int64, error) {
	iter := r.session.Session.Query(stmt, key).WithContext(ctx).Iter()
	var out []int64
	var v int64
	for iter.Scan(&v) {
		out = append(out, v)
	}
	return out, iter.Close()
}

func (r *repo) load(ctx context.Context, ids []int64) ([]Webhook, error) {
	out := make([]Webhook, 0, len(ids))
	for _, id := range ids {
		w, err := r.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if w != nil {
			out = append(out, *w)
		}
	}
	return out, nil
}

func (r *repo) ListByRoom(ctx context.Context, roomID int64) ([]Webhook, error) {
	ids, err := r.ids(ctx, "SELECT id FROM webhooks_by_room WHERE room_id = ?", roomID)
	if err != nil {
		return nil, err
	}
	return r.load(ctx, ids)
}

func (r *repo) ListBySpace(ctx context.Context, spaceID int64) ([]Webhook, error) {
	ids, err := r.ids(ctx, "SELECT id FROM webhooks_by_space WHERE space_id = ?", spaceID)
	if err != nil {
		return nil, err
	}
	return r.load(ctx, ids)
}

func (r *repo) ListByApplication(ctx context.Context, appID int64) ([]int64, error) {
	return r.ids(ctx, "SELECT id FROM webhooks_by_application WHERE application_id = ?", appID)
}

func (r *repo) count(ctx context.Context, stmt string, key int64) (int, error) {
	var n int64
	if err := r.session.Session.Query(stmt, key).WithContext(ctx).Scan(&n); err != nil {
		return 0, err
	}
	return int(n), nil
}

func (r *repo) CountByRoom(ctx context.Context, roomID int64) (int, error) {
	return r.count(ctx, "SELECT COUNT(*) FROM webhooks_by_room WHERE room_id = ?", roomID)
}

func (r *repo) CountBySpace(ctx context.Context, spaceID int64) (int, error) {
	return r.count(ctx, "SELECT COUNT(*) FROM webhooks_by_space WHERE space_id = ?", spaceID)
}

// The columns Update may write.
const (
	ColName         = "name"
	ColAvatar       = "avatar"
	ColMassMentions = "mass_mentions"
	ColTokenHash    = "token_hash"
	ColRemote       = "remote"
	ColSettings     = "settings"
	ColState        = "state" // with state_reason
)

func webhookUpdate(w *Webhook, move bool, cols []string) (string, []any) {
	sets := make([]string, 0, len(cols)+2)
	args := make([]interface{}, 0, len(cols)+3)
	if move {
		sets, args = append(sets, "room_id = ?"), append(args, w.RoomID)
	}
	seen := map[string]bool{}
	for _, col := range cols {
		if seen[col] {
			continue
		}
		seen[col] = true
		switch col {
		case ColName:
			sets, args = append(sets, "name = ?"), append(args, w.Name)
		case ColAvatar:
			sets, args = append(sets, "avatar = ?"), append(args, w.Avatar)
		case ColMassMentions:
			sets, args = append(sets, "mass_mentions = ?"), append(args, w.MassMentions)
		case ColTokenHash:
			sets, args = append(sets, "token_hash = ?"), append(args, w.TokenHash)
		case ColRemote:
			sets, args = append(sets, "remote = ?"), append(args, w.Remote)
		case ColSettings:
			sets, args = append(sets, "settings = ?"), append(args, w.Settings)
		case ColState:
			sets, args = append(sets, "state = ?", "state_reason = ?"), append(args, w.State, w.StateReason)
		}
	}
	sets, args = append(sets, "updated_at = ?"), append(args, w.UpdatedAt, w.ID)
	return "UPDATE webhooks SET " + strings.Join(sets, ", ") + " WHERE id = ?", args
}

func (r *repo) Update(ctx context.Context, w *Webhook, cols ...string) error {
	stmt, args := webhookUpdate(w, false, cols)
	// A delete racing this leaves at most a partial row without a type, which Get answers as
	// absent.
	return r.session.Session.Query(stmt, args...).
		WithContext(ctx).Exec()
}

func (r *repo) Move(ctx context.Context, w *Webhook, fromRoomID int64, cols ...string) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.SetConsistency(gocql.Quorum)
	stmt, args := webhookUpdate(w, true, cols)
	b.Query(stmt, args...)
	b.Query("DELETE FROM webhooks_by_room WHERE room_id = ? AND id = ?", fromRoomID, w.ID)
	b.Query("INSERT INTO webhooks_by_room (room_id, id, type) VALUES (?, ?, ?)", w.RoomID, w.ID, w.Type)
	b.Query("INSERT INTO webhooks_by_space (space_id, id, room_id, type) VALUES (?, ?, ?, ?)", w.SpaceID, w.ID, w.RoomID, w.Type)
	return r.session.ExecuteBatch(b)
}

func (r *repo) Delete(ctx context.Context, w *Webhook) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	b.SetConsistency(gocql.Quorum)
	b.Query("DELETE FROM webhooks WHERE id = ?", w.ID)
	b.Query("DELETE FROM webhooks_by_room WHERE room_id = ? AND id = ?", w.RoomID, w.ID)
	b.Query("DELETE FROM webhooks_by_space WHERE space_id = ? AND id = ?", w.SpaceID, w.ID)
	if w.ApplicationID != nil {
		b.Query("DELETE FROM webhooks_by_application WHERE application_id = ? AND id = ?", *w.ApplicationID, w.ID)
	}
	return r.session.ExecuteBatch(b)
}

func (r *repo) TouchLastUsed(ctx context.Context, id int64, at time.Time) error {
	return r.session.Session.Query("UPDATE webhooks SET last_used_at = ? WHERE id = ?", at, id).WithContext(ctx).Exec()
}
