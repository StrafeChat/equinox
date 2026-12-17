package auth

import (
	"context"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

// SessionRevokedHook is told about every revoked session (sign-out, sign-out everywhere,
// a password reset, an instance ban), after the revocation is stored. The push module
// sets it to drop the session's push subscription, so a signed-out device stops getting
// notifications at once. Injected at startup like the middleware resolvers, because push
// cannot be imported from here (it imports auth).
type SessionRevokedHook func(ctx context.Context, userID, sessionID int64)

var sessionRevokedHook SessionRevokedHook

// SetSessionRevokedHook installs the hook (nil removes it).
func SetSessionRevokedHook(h SessionRevokedHook) { sessionRevokedHook = h }

type SessionRepository interface {
	Create(ctx context.Context, s *Session) error
	GetByTokenHash(ctx context.Context, tokenHash string) (*Session, error)
	GetByUserSession(ctx context.Context, userID, sessionID int64) (*Session, error)
	ListByUser(ctx context.Context, userID int64) ([]Session, error)
	Revoke(ctx context.Context, userID, sessionID int64) error
	RevokeAllForUser(ctx context.Context, userID int64) error
	// DeleteAllForUser hard-deletes every session row of a deleted account (account_delete.go).
	DeleteAllForUser(ctx context.Context, userID int64) error
}

var sessionsByUserTable = table.New(table.Metadata{
	Name:    "sessions_by_user",
	Columns: []string{"user_id", "session_id", "token_hash", "created_at", "expires_at", "ip_address", "user_agent", "device_name", "revoked_at"},
	PartKey: []string{"user_id"},
	SortKey: []string{"session_id"},
})

var sessionsByTokenTable = table.New(table.Metadata{
	Name:    "sessions_by_token",
	Columns: []string{"token_hash", "user_id", "session_id", "created_at", "expires_at", "ip_address", "user_agent", "device_name", "revoked_at"},
	PartKey: []string{"token_hash"},
})

type scyllaSessionRepo struct {
	session gocqlx.Session
}

func NewSessionRepository(session gocqlx.Session) SessionRepository {
	return &scyllaSessionRepo{session: session}
}

func (r *scyllaSessionRepo) Create(ctx context.Context, s *Session) error {
	b := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	stmt1, _ := sessionsByUserTable.Insert()
	b.Query(stmt1, s.UserID, s.SessionID, s.TokenHash, s.CreatedAt, s.ExpiresAt, s.IPAddress, s.UserAgent, s.DeviceName, s.RevokedAt)
	stmt2, _ := sessionsByTokenTable.Insert()
	b.Query(stmt2, s.TokenHash, s.UserID, s.SessionID, s.CreatedAt, s.ExpiresAt, s.IPAddress, s.UserAgent, s.DeviceName, s.RevokedAt)
	return r.session.ExecuteBatch(b)
}

func (r *scyllaSessionRepo) GetByTokenHash(ctx context.Context, tokenHash string) (*Session, error) {
	var s Session
	stmt, names := sessionsByTokenTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(tokenHash).Get(&s); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return canonicalSession(ctx, r, tokenHash, &s)
}

// canonicalSession treats the token index (or its Redis copy) only as a locator.
// Revocation writes the by-user row first; a crash or failed invalidation must
// never make the index authoritative. A failed canonical read has no fallback.
func canonicalSession(ctx context.Context, repo SessionRepository, tokenHash string, index *Session) (*Session, error) {
	if index == nil || index.TokenHash != tokenHash {
		return nil, nil
	}
	live, err := repo.GetByUserSession(ctx, index.UserID, index.SessionID)
	if err != nil || live == nil {
		return nil, err
	}
	if live.UserID != index.UserID || live.SessionID != index.SessionID || live.TokenHash != tokenHash {
		return nil, nil
	}
	// An index from an older writer may already know a revoke. Never undo it.
	copy := *live
	if copy.RevokedAt.IsZero() && !index.RevokedAt.IsZero() {
		copy.RevokedAt = index.RevokedAt
	}
	return &copy, nil
}

func (r *scyllaSessionRepo) GetByUserSession(ctx context.Context, userID, sessionID int64) (*Session, error) {
	var s Session
	stmt, names := sessionsByUserTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(userID, sessionID).Get(&s); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

func (r *scyllaSessionRepo) ListByUser(ctx context.Context, userID int64) ([]Session, error) {
	stmt, names := sessionsByUserTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(userID).Iter()
	defer iter.Close()

	var out []Session
	var row Session
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *scyllaSessionRepo) Revoke(ctx context.Context, userID, sessionID int64) error {
	now := time.Now().UTC()

	stmt, names := sessionsByUserTable.Update("revoked_at")
	q := r.session.Query(stmt, names).WithContext(ctx)
	if err := q.Bind(now, userID, sessionID).ExecRelease(); err != nil {
		return err
	}

	var s Session
	stmt, names = sessionsByUserTable.Get()
	q = r.session.Query(stmt, names).WithContext(ctx)
	if err := q.Bind(userID, sessionID).GetRelease(&s); err != nil {
		if err == gocql.ErrNotFound {
			return nil
		}
		return err
	}

	stmt, names = sessionsByTokenTable.Update("revoked_at")
	q = r.session.Query(stmt, names).WithContext(ctx)
	if err := q.Bind(now, s.TokenHash).ExecRelease(); err != nil {
		return err
	}
	if sessionRevokedHook != nil {
		sessionRevokedHook(ctx, userID, sessionID)
	}
	return nil
}

func (r *scyllaSessionRepo) RevokeAllForUser(ctx context.Context, userID int64) error {
	sessions, err := r.ListByUser(ctx, userID)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.RevokedAt.IsZero() {
			if err := r.Revoke(ctx, userID, s.SessionID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Renew moves a session's expiry (session_renew.go). Both rows, each only if it still exists:
// a plain UPDATE would recreate a deleted session as a bare row, and revoked_at is left as it
// is, so renewing never undoes a revoke.
func (r *scyllaSessionRepo) Renew(ctx context.Context, s *Session, expiresAt time.Time) error {
	applied, err := r.session.Session.Query(
		"UPDATE sessions_by_user SET expires_at = ? WHERE user_id = ? AND session_id = ? IF EXISTS",
		expiresAt, s.UserID, s.SessionID,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return err
	}
	if !applied {
		return ErrSessionGone
	}
	applied, err = r.session.Session.Query(
		"UPDATE sessions_by_token SET expires_at = ? WHERE token_hash = ? IF EXISTS",
		expiresAt, s.TokenHash,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return err
	}
	if !applied {
		return ErrSessionGone
	}
	return nil
}
