package discover

import (
	"context"
	"encoding/json"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

var listingsTable = table.New(table.Metadata{
	Name:    "discover_listings",
	Columns: []string{"kind", "id", "status", "tagline", "tags", "requested_by", "requested_at", "reviewed_by", "reviewed_at", "note", "federate_opt_out"},
	PartKey: []string{"kind"},
	SortKey: []string{"id"},
})

// One partition: a directory is hundreds of rows. Clustering on domain first lets a peer's
// whole set be replaced or dropped in one range delete.
var remoteListingsTable = table.New(table.Metadata{
	Name: "discover_remote_listings",
	Columns: []string{
		"bucket", "domain", "space_id", "name", "name_acronym", "icon", "banner",
		"description", "tagline", "tags", "member_count", "online_count", "fetched_at", "events",
	},
	PartKey: []string{"bucket"},
	SortKey: []string{"domain", "space_id"},
})

var remoteBotsTable = table.New(table.Metadata{
	Name: "discover_remote_bots",
	Columns: []string{
		"bucket", "domain", "application_id", "bot_id", "name", "description", "icon",
		"username", "display_name", "avatar", "tagline", "tags", "fetched_at", "about",
	},
	PartKey: []string{"bucket"},
	SortKey: []string{"domain", "application_id"},
})

const remoteBucket = 0

var themesTable = table.New(table.Metadata{
	Name:    "discover_themes",
	Columns: []string{"bucket", "id", "author_id", "name", "appearance", "colors", "css", "created_at", "updated_at"},
	PartKey: []string{"bucket"},
	SortKey: []string{"id"},
})

const themeBucket = 0

type Repository interface {
	Get(ctx context.Context, kind string, id int64) (*Listing, error)
	Put(ctx context.Context, l *Listing) error
	Delete(ctx context.Context, kind string, id int64) error
	// List is every listing of a kind, whatever its status.
	List(ctx context.Context, kind string) ([]Listing, error)

	// ReplaceRemote swaps everything known about one peer's directory for what it just
	// said, in that order: a space or bot it stopped listing disappears here too.
	ReplaceRemote(ctx context.Context, domain string, dir RemoteDirectory) error
	// DropRemote forgets a peer's directory (it went away, or was blocked).
	DropRemote(ctx context.Context, domain string) error
	// ListRemote is every peer listing this instance currently knows.
	ListRemote(ctx context.Context) ([]RemoteListing, error)
	// ListRemoteBots is every bot peers list.
	ListRemoteBots(ctx context.Context) ([]RemoteBot, error)
	// GetRemote is one peer's listing of one space, for the join path.
	GetRemote(ctx context.Context, domain string, spaceID int64) (*RemoteListing, error)

	// GetTheme, PutTheme and DeleteTheme are a theme's content (themes.go).
	GetTheme(ctx context.Context, id int64) (*Theme, error)
	PutTheme(ctx context.Context, t *Theme) error
	DeleteTheme(ctx context.Context, id int64) error
}

type repo struct{ session gocqlx.Session }

func NewRepository(session gocqlx.Session) Repository { return &repo{session: session} }

func (r *repo) Get(ctx context.Context, kind string, id int64) (*Listing, error) {
	var l Listing
	stmt, names := listingsTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(kind, id).Get(&l); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &l, nil
}

func (r *repo) Put(ctx context.Context, l *Listing) error {
	stmt, names := listingsTable.Insert()
	return r.session.Query(stmt, names).WithContext(ctx).BindStruct(l).ExecRelease()
}

func (r *repo) Delete(ctx context.Context, kind string, id int64) error {
	stmt, names := listingsTable.Delete()
	return r.session.Query(stmt, names).WithContext(ctx).Bind(kind, id).ExecRelease()
}

func (r *repo) ReplaceRemote(ctx context.Context, domain string, dir RemoteDirectory) error {
	if err := r.DropRemote(ctx, domain); err != nil {
		return err
	}
	stmt, names := remoteListingsTable.Insert()
	for i := range dir.Spaces {
		l := dir.Spaces[i]
		l.Domain = domain
		if len(l.Events) > 0 {
			raw, err := json.Marshal(l.Events)
			if err != nil {
				return err
			}
			l.EventsJSON = string(raw)
		}
		if err := r.session.Query(stmt, names).WithContext(ctx).BindStructMap(&l, map[string]interface{}{"bucket": remoteBucket}).ExecRelease(); err != nil {
			return err
		}
	}
	stmt, names = remoteBotsTable.Insert()
	for i := range dir.Bots {
		b := dir.Bots[i]
		b.Domain = domain
		if b.About != nil {
			raw, err := json.Marshal(b.About)
			if err != nil {
				return err
			}
			b.AboutJSON = string(raw)
		}
		if err := r.session.Query(stmt, names).WithContext(ctx).BindStructMap(&b, map[string]interface{}{"bucket": remoteBucket}).ExecRelease(); err != nil {
			return err
		}
	}
	return nil
}

func (r *repo) DropRemote(ctx context.Context, domain string) error {
	for _, stmt := range []string{
		"DELETE FROM discover_remote_listings WHERE bucket = ? AND domain = ?",
		"DELETE FROM discover_remote_bots WHERE bucket = ? AND domain = ?",
	} {
		q := r.session.Session.Query(stmt, remoteBucket, domain).WithContext(ctx)
		err := q.Exec()
		q.Release()
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *repo) ListRemoteBots(ctx context.Context) ([]RemoteBot, error) {
	stmt, names := remoteBotsTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var out []RemoteBot
	if err := q.Bind(remoteBucket).Select(&out); err != nil && err != gocql.ErrNotFound {
		return nil, err
	}
	for i := range out {
		if out[i].AboutJSON != "" {
			_ = json.Unmarshal([]byte(out[i].AboutJSON), &out[i].About)
		}
	}
	return out, nil
}

func (r *repo) ListRemote(ctx context.Context) ([]RemoteListing, error) {
	stmt, names := remoteListingsTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var out []RemoteListing
	if err := q.Bind(remoteBucket).Select(&out); err != nil && err != gocql.ErrNotFound {
		return nil, err
	}
	return out, nil
}

func (r *repo) GetRemote(ctx context.Context, domain string, spaceID int64) (*RemoteListing, error) {
	stmt, names := remoteListingsTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	var l RemoteListing
	if err := q.Bind(remoteBucket, domain, spaceID).Get(&l); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &l, nil
}

func (r *repo) List(ctx context.Context, kind string) ([]Listing, error) {
	stmt, names := listingsTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx).Bind(kind)
	var out []Listing
	if err := q.SelectRelease(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *repo) GetTheme(ctx context.Context, id int64) (*Theme, error) {
	var t Theme
	stmt, names := themesTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(themeBucket, id).Get(&t); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

func (r *repo) PutTheme(ctx context.Context, t *Theme) error {
	t.Bucket = themeBucket
	stmt, names := themesTable.Insert()
	return r.session.Query(stmt, names).WithContext(ctx).BindStruct(t).ExecRelease()
}

func (r *repo) DeleteTheme(ctx context.Context, id int64) error {
	stmt, names := themesTable.Delete()
	return r.session.Query(stmt, names).WithContext(ctx).Bind(themeBucket, id).ExecRelease()
}
