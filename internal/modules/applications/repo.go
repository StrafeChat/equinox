package applications

import (
	"context"
	"strconv"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

var applicationsTable = table.New(table.Metadata{
	Name:    "applications",
	Columns: []string{"id", "owner_id", "name", "description", "icon", "secret_hash", "bot_user_id", "bot_public", "redirect_uris", "created_at", "updated_at", "install_permissions", "disclosure", "asks_changed_at"},
	PartKey: []string{"id"},
})

var applicationsByOwnerTable = table.New(table.Metadata{
	Name:    "applications_by_owner",
	Columns: []string{"owner_id", "id", "created_at"},
	PartKey: []string{"owner_id"},
	SortKey: []string{"id"},
})

// Repository stores applications and the two token lookup tables. OAuth grant tables are in
// the oauth package's repository, kept separate so each module owns its own storage.
type Repository interface {
	// Create enforces MaxAppsPerUser before writing either row.
	Create(ctx context.Context, a *Application) error
	GetByID(ctx context.Context, id int64) (*Application, error)
	ListByOwner(ctx context.Context, ownerID int64) ([]Application, error)
	Update(ctx context.Context, a *Application) error
	AttachBot(ctx context.Context, appID, botID int64, at time.Time) error
	Delete(ctx context.Context, id, ownerID int64) error

	// Bot tokens: one live token per bot, hashed. SetBotToken replaces any previous one.
	SetBotToken(ctx context.Context, appID, botUserID int64, tokenHash string) error
	ResolveBotToken(ctx context.Context, tokenHash string) (botUserID, appID int64, err error)
	// DeleteBotToken drops an application's live bot token (both tables), for a bot whose
	// account is being deleted.
	DeleteBotToken(ctx context.Context, appID int64) error
	// FindByBotUser scans the applications table for the one whose bot is botUserID. Only
	// for the two legacy bots whose user id is not their application's id; admin-only.
	FindByBotUser(ctx context.Context, botUserID int64) (*Application, error)
}

type repo struct {
	session gocqlx.Session
}

func NewRepository(session gocqlx.Session) Repository {
	return &repo{session: session}
}

func (r *repo) Create(ctx context.Context, a *Application) error {
	ctx, release, err := cluster.BeginListWrite(ctx, r.session, "applications:"+strconv.FormatInt(a.OwnerID, 10))
	if err != nil {
		return err
	}
	defer release()
	// The owner index and application are in the same logged batch. Count
	// the index directly instead of loading every application and its secrets.
	var count int
	if err := r.session.Session.Query("SELECT count(*) FROM applications_by_owner WHERE owner_id = ?", a.OwnerID).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&count); err != nil {
		return err
	}
	if count >= MaxAppsPerUser {
		return ErrTooMany
	}

	batch := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.SetConsistency(gocql.Quorum)
	stmt, _ := applicationsTable.Insert()
	batch.Query(stmt, a.ID, a.OwnerID, a.Name, a.Description, a.Icon, a.SecretHash, a.BotUserID, a.BotPublic, a.RedirectURIs, a.CreatedAt, a.UpdatedAt, a.InstallPermissions, a.DisclosureJSON, a.AsksChangedAt)
	stmt, _ = applicationsByOwnerTable.Insert()
	batch.Query(stmt, a.OwnerID, a.ID, a.CreatedAt)
	return r.session.ExecuteBatch(batch)
}

func (r *repo) GetByID(ctx context.Context, id int64) (*Application, error) {
	stmt, names := applicationsTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var a Application
	if err := q.Bind(id).Get(&a); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &a, nil
}

func (r *repo) ListByOwner(ctx context.Context, ownerID int64) ([]Application, error) {
	var ids []struct {
		ID int64 `db:"id"`
	}
	q := r.session.Query("SELECT id FROM applications_by_owner WHERE owner_id = ?", []string{"owner_id"}).WithContext(ctx)
	if err := q.Bind(ownerID).SelectRelease(&ids); err != nil && err != gocql.ErrNotFound {
		return nil, err
	}
	out := make([]Application, 0, len(ids))
	for _, row := range ids {
		a, err := r.GetByID(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		if a != nil {
			out = append(out, *a)
		}
	}
	return out, nil
}

func (r *repo) Update(ctx context.Context, a *Application) error {
	stmt, names := applicationsTable.Update("name", "description", "icon", "secret_hash", "bot_public", "redirect_uris", "updated_at", "install_permissions", "disclosure", "asks_changed_at")
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	return q.Bind(a.Name, a.Description, a.Icon, a.SecretHash, a.BotPublic, a.RedirectURIs, a.UpdatedAt, a.InstallPermissions, a.DisclosureJSON, a.AsksChangedAt, a.ID).Exec()
}

// Link the account without writing back the visibility or other settings
// the owner may have changed while the bot was being created.
func (r *repo) AttachBot(ctx context.Context, appID, botID int64, at time.Time) error {
	applied, err := r.session.Query("UPDATE applications SET bot_user_id = ?, updated_at = ? WHERE id = ? IF EXISTS", nil).
		WithContext(ctx).Bind(botID, at, appID).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return ErrNotFound
	}
	return nil
}

func (r *repo) Delete(ctx context.Context, id, ownerID int64) error {
	// The live bot token goes with the app: look it up first so the bot can no longer
	// authenticate once its application is gone.
	var prev string
	err := r.session.Query("SELECT token_hash FROM bot_token_by_app WHERE application_id = ?", []string{"application_id"}).
		WithContext(ctx).Bind(id).GetRelease(&prev)
	if err != nil && err != gocql.ErrNotFound {
		return err
	}
	batch := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.Query("DELETE FROM applications WHERE id = ?", id)
	batch.Query("DELETE FROM application_commands WHERE application_id = ?", id)
	batch.Query("DELETE FROM applications_by_owner WHERE owner_id = ? AND id = ?", ownerID, id)
	batch.Query("DELETE FROM bot_token_by_app WHERE application_id = ?", id)
	if prev != "" {
		batch.Query("DELETE FROM bot_tokens WHERE token_hash = ?", prev)
	}
	return r.session.ExecuteBatch(batch)
}

func (r *repo) SetBotToken(ctx context.Context, appID, botUserID int64, tokenHash string) error {
	// Drop the previous token for this app so a reset invalidates the old one.
	var prev string
	err := r.session.Query("SELECT token_hash FROM bot_token_by_app WHERE application_id = ?", []string{"application_id"}).
		WithContext(ctx).Bind(appID).GetRelease(&prev)
	if err != nil && err != gocql.ErrNotFound {
		return err
	}
	batch := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	if prev != "" {
		batch.Query("DELETE FROM bot_tokens WHERE token_hash = ?", prev)
	}
	batch.Query("INSERT INTO bot_tokens (token_hash, bot_user_id, application_id, created_at) VALUES (?, ?, ?, ?)",
		tokenHash, botUserID, appID, time.Now().UTC())
	batch.Query("INSERT INTO bot_token_by_app (application_id, token_hash) VALUES (?, ?)", appID, tokenHash)
	return r.session.ExecuteBatch(batch)
}

func (r *repo) ResolveBotToken(ctx context.Context, tokenHash string) (int64, int64, error) {
	var row struct {
		BotUserID     int64 `db:"bot_user_id"`
		ApplicationID int64 `db:"application_id"`
	}
	err := r.session.Query("SELECT bot_user_id, application_id FROM bot_tokens WHERE token_hash = ?", []string{"token_hash"}).
		WithContext(ctx).Bind(tokenHash).GetRelease(&row)
	if err == gocql.ErrNotFound {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	return row.BotUserID, row.ApplicationID, nil
}

func (r *repo) DeleteBotToken(ctx context.Context, appID int64) error {
	var prev string
	err := r.session.Query("SELECT token_hash FROM bot_token_by_app WHERE application_id = ?", []string{"application_id"}).
		WithContext(ctx).Bind(appID).GetRelease(&prev)
	if err != nil && err != gocql.ErrNotFound {
		return err
	}
	batch := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.Query("DELETE FROM bot_token_by_app WHERE application_id = ?", appID)
	if prev != "" {
		batch.Query("DELETE FROM bot_tokens WHERE token_hash = ?", prev)
	}
	return r.session.ExecuteBatch(batch)
}

func (r *repo) FindByBotUser(ctx context.Context, botUserID int64) (*Application, error) {
	iter := r.session.Session.Query("SELECT id, bot_user_id FROM applications").WithContext(ctx).Iter()
	var appID, bot int64
	found := int64(0)
	for iter.Scan(&appID, &bot) {
		if bot == botUserID {
			found = appID
			break
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if found == 0 {
		return nil, nil
	}
	return r.GetByID(ctx, found)
}
