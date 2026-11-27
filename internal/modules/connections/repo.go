package connections

import (
	"context"
	"errors"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

var connectionsTable = table.New(table.Metadata{
	Name: "user_connections",
	Columns: []string{"user_id", "provider", "external_id", "name", "url", "method", "status", "visibility", "position",
		"proof", "misses", "verified_at", "checked_at", "created_at"},
	PartKey: []string{"user_id"},
	SortKey: []string{"provider", "external_id"},
})

// RecheckRef names one connection on the weekly re-check list.
type RecheckRef struct {
	UserID     int64  `db:"user_id"`
	Provider   string `db:"provider"`
	ExternalID string `db:"external_id"`
}

// Repository stores connections, their one-account claims, the re-check list and the
// per-account settings.
type Repository interface {
	List(ctx context.Context, userID int64) ([]Connection, error)
	Get(ctx context.Context, userID int64, provider, externalID string) (*Connection, error)
	Put(ctx context.Context, c *Connection) error
	Delete(ctx context.Context, userID int64, provider, externalID string) error
	// Claim records that userID has (provider, externalID), if nobody else has: it returns the
	// account that holds it (userID itself when the claim was made or was already its own).
	Claim(ctx context.Context, provider, externalID string, userID int64) (int64, error)
	// Release drops the claim, if it is userID's.
	Release(ctx context.Context, provider, externalID string, userID int64) error
	AddRecheck(ctx context.Context, bucket int, ref RecheckRef) error
	RemoveRecheck(ctx context.Context, bucket int, ref RecheckRef) error
	RecheckBucket(ctx context.Context, bucket int) ([]RecheckRef, error)
	PublicPage(ctx context.Context, userID int64) (bool, error)
	SetPublicPage(ctx context.Context, userID int64, on bool) error
	DeleteSettings(ctx context.Context, userID int64) error
}

type repo struct{ session gocqlx.Session }

// NewRepository is the Scylla repository.
func NewRepository(session gocqlx.Session) Repository { return &repo{session: session} }

func (r *repo) List(ctx context.Context, userID int64) ([]Connection, error) {
	stmt, names := connectionsTable.Select()
	var out []Connection
	err := r.session.Query(stmt, names).WithContext(ctx).BindMap(map[string]interface{}{"user_id": userID}).SelectRelease(&out)
	return out, err
}

func (r *repo) Get(ctx context.Context, userID int64, provider, externalID string) (*Connection, error) {
	stmt, names := connectionsTable.Get()
	var c Connection
	err := r.session.Query(stmt, names).WithContext(ctx).
		BindMap(map[string]interface{}{"user_id": userID, "provider": provider, "external_id": externalID}).GetRelease(&c)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (r *repo) Put(ctx context.Context, c *Connection) error {
	stmt, names := connectionsTable.Insert()
	return r.session.Query(stmt, names).WithContext(ctx).BindStruct(c).ExecRelease()
}

func (r *repo) Delete(ctx context.Context, userID int64, provider, externalID string) error {
	return r.session.Session.Query("DELETE FROM user_connections WHERE user_id = ? AND provider = ? AND external_id = ?",
		userID, provider, externalID).WithContext(ctx).Exec()
}

func (r *repo) Claim(ctx context.Context, provider, externalID string, userID int64) (int64, error) {
	var holder int64
	var gotProvider, gotExternal string
	applied, err := r.session.Session.Query(
		"INSERT INTO connections_by_external (provider, external_id, user_id) VALUES (?, ?, ?) IF NOT EXISTS",
		provider, externalID, userID).WithContext(ctx).ScanCAS(&gotProvider, &gotExternal, &holder)
	if err != nil {
		return 0, err
	}
	if applied {
		return userID, nil
	}
	return holder, nil
}

func (r *repo) Release(ctx context.Context, provider, externalID string, userID int64) error {
	return r.session.Session.Query("DELETE FROM connections_by_external WHERE provider = ? AND external_id = ? IF user_id = ?",
		provider, externalID, userID).WithContext(ctx).Exec()
}

func (r *repo) AddRecheck(ctx context.Context, bucket int, ref RecheckRef) error {
	return r.session.Session.Query("INSERT INTO connections_recheck (bucket, user_id, provider, external_id) VALUES (?, ?, ?, ?)",
		bucket, ref.UserID, ref.Provider, ref.ExternalID).WithContext(ctx).Exec()
}

func (r *repo) RemoveRecheck(ctx context.Context, bucket int, ref RecheckRef) error {
	return r.session.Session.Query("DELETE FROM connections_recheck WHERE bucket = ? AND user_id = ? AND provider = ? AND external_id = ?",
		bucket, ref.UserID, ref.Provider, ref.ExternalID).WithContext(ctx).Exec()
}

func (r *repo) RecheckBucket(ctx context.Context, bucket int) ([]RecheckRef, error) {
	var out []RecheckRef
	err := r.session.Query("SELECT user_id, provider, external_id FROM connections_recheck WHERE bucket = ?", []string{"bucket"}).
		WithContext(ctx).BindMap(map[string]interface{}{"bucket": bucket}).SelectRelease(&out)
	return out, err
}

func (r *repo) PublicPage(ctx context.Context, userID int64) (bool, error) {
	var on bool
	err := r.session.Session.Query("SELECT public_page FROM connection_settings WHERE user_id = ?", userID).WithContext(ctx).Scan(&on)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	return on, err
}

func (r *repo) SetPublicPage(ctx context.Context, userID int64, on bool) error {
	return r.session.Session.Query("INSERT INTO connection_settings (user_id, public_page) VALUES (?, ?)", userID, on).WithContext(ctx).Exec()
}

func (r *repo) DeleteSettings(ctx context.Context, userID int64) error {
	return r.session.Session.Query("DELETE FROM connection_settings WHERE user_id = ?", userID).WithContext(ctx).Exec()
}
