package oauth

import (
	"context"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

type codeRow struct {
	UserID        int64
	ApplicationID int64
	Scopes        []string
	RedirectURI   string
	CreatedAt     time.Time
	// PKCE (RFC 7636): set when the authorization request carried a code_challenge; the
	// token exchange must then present the matching code_verifier.
	CodeChallenge       string
	CodeChallengeMethod string
}

type tokenRow struct {
	UserID        int64
	ApplicationID int64
	Scopes        []string
	RefreshHash   string
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

type Repository interface {
	SaveCode(ctx context.Context, codeHash string, r codeRow) error
	// TakeCode reads and deletes a code (single use); returns nil if absent.
	TakeCode(ctx context.Context, codeHash string) (*codeRow, error)

	SaveToken(ctx context.Context, tokenHash string, r tokenRow) error
	ResolveToken(ctx context.Context, tokenHash string) (*tokenRow, error)
	FindByRefresh(ctx context.Context, refreshHash string) (tokenHash string, r *tokenRow, err error)
	// DeleteToken removes an access token and its refresh index entry.
	DeleteToken(ctx context.Context, tokenHash string) error

	// SwapGrant makes next current only while current is expected. Empty expected
	// creates a new grant; empty next deletes the matching grant.
	SwapGrant(ctx context.Context, userID, appID int64, expected, next string, scopes []string, created time.Time) (bool, error)
	ListGrants(ctx context.Context, userID int64) ([]Grant, error)
	// GrantTokenHash returns the access token currently recorded for a (user, app) grant,
	// or "" when there is none.
	GrantTokenHash(ctx context.Context, userID, appID int64) (string, error)
}

type repo struct{ session gocqlx.Session }

func NewRepository(session gocqlx.Session) Repository { return &repo{session: session} }

func (r *repo) SaveCode(ctx context.Context, codeHash string, c codeRow) error {
	return r.session.Query(
		"INSERT INTO oauth_codes (code_hash, user_id, application_id, scopes, redirect_uri, created_at, code_challenge, code_challenge_method) VALUES (?, ?, ?, ?, ?, ?, ?, ?) USING TTL ?",
		nil).WithContext(ctx).
		Bind(codeHash, c.UserID, c.ApplicationID, c.Scopes, c.RedirectURI, c.CreatedAt, c.CodeChallenge, c.CodeChallengeMethod, int(CodeTTL.Seconds())).ExecRelease()
}

func (r *repo) TakeCode(ctx context.Context, codeHash string) (*codeRow, error) {
	var c codeRow
	q := r.session.Query("SELECT user_id, application_id, scopes, redirect_uri, created_at, code_challenge, code_challenge_method FROM oauth_codes WHERE code_hash = ?", nil).
		WithContext(ctx).Bind(codeHash)
	err := q.Scan(&c.UserID, &c.ApplicationID, &c.Scopes, &c.RedirectURI, &c.CreatedAt, &c.CodeChallenge, &c.CodeChallengeMethod)
	q.Release()
	if err == gocql.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Atomic single-use claim via LWT: two concurrent exchanges race here and at most one
	// sees applied == true. If the delete fails, refuse to mint a token.
	//
	// MapScanCAS, not ScanCAS(): Scylla answers a conditional delete with [applied] AND the
	// row it removed, so a bare ScanCAS() failed "not enough columns to scan into" on every
	// successful claim - and every token exchange answered server_error.
	applied, err := r.session.Session.Query("DELETE FROM oauth_codes WHERE code_hash = ? IF EXISTS", codeHash).
		WithContext(ctx).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, nil
	}
	return &c, nil
}

func (r *repo) SaveToken(ctx context.Context, tokenHash string, t tokenRow) error {
	batch := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.SetConsistency(gocql.Quorum)
	batch.Query(
		"INSERT INTO oauth_tokens (token_hash, user_id, application_id, scopes, refresh_hash, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?) USING TTL ?",
		tokenHash, t.UserID, t.ApplicationID, t.Scopes, t.RefreshHash, t.ExpiresAt, t.CreatedAt, int(RefreshTTL.Seconds()))
	batch.Query("INSERT INTO oauth_tokens_by_refresh (refresh_hash, token_hash) VALUES (?, ?) USING TTL ?", t.RefreshHash, tokenHash, int(RefreshTTL.Seconds()))
	return r.session.ExecuteBatch(batch)
}

func (r *repo) ResolveToken(ctx context.Context, tokenHash string) (*tokenRow, error) {
	var t tokenRow
	q := r.session.Query("SELECT user_id, application_id, scopes, refresh_hash, expires_at, created_at FROM oauth_tokens WHERE token_hash = ?", nil).
		WithContext(ctx).Bind(tokenHash)
	q.SetConsistency(gocql.Quorum)
	defer q.Release()
	err := q.Scan(&t.UserID, &t.ApplicationID, &t.Scopes, &t.RefreshHash, &t.ExpiresAt, &t.CreatedAt)
	if err == gocql.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (r *repo) FindByRefresh(ctx context.Context, refreshHash string) (string, *tokenRow, error) {
	var th string
	q := r.session.Query("SELECT token_hash FROM oauth_tokens_by_refresh WHERE refresh_hash = ?", nil).
		WithContext(ctx).Bind(refreshHash)
	q.SetConsistency(gocql.Quorum)
	err := q.Scan(&th)
	q.Release()
	if err == gocql.ErrNotFound {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	t, err := r.ResolveToken(ctx, th)
	if err != nil || t == nil {
		return "", nil, err
	}
	return th, t, nil
}

func (r *repo) DeleteToken(ctx context.Context, tokenHash string) error {
	t, err := r.ResolveToken(ctx, tokenHash)
	if err != nil {
		return err
	}
	batch := r.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.Query("DELETE FROM oauth_tokens WHERE token_hash = ?", tokenHash)
	if t != nil && t.RefreshHash != "" {
		batch.Query("DELETE FROM oauth_tokens_by_refresh WHERE refresh_hash = ?", t.RefreshHash)
	}
	return r.session.ExecuteBatch(batch)
}

// The grant row, not either token index, is the authority on which pair is
// live. All changes to that row take part in the same Paxos sequence, also
// across API processes and regions.
func (r *repo) SwapGrant(ctx context.Context, userID, appID int64, expected, next string, scopes []string, created time.Time) (bool, error) {
	var q *gocql.Query
	switch {
	case next == "":
		q = r.session.Session.Query("DELETE FROM oauth_grants_by_user WHERE user_id = ? AND application_id = ? IF token_hash = ?", userID, appID, expected)
	case expected == "":
		q = r.session.Session.Query("INSERT INTO oauth_grants_by_user (user_id, application_id, scopes, token_hash, created_at) VALUES (?, ?, ?, ?, ?) IF NOT EXISTS", userID, appID, scopes, next, created)
	default:
		q = r.session.Session.Query("UPDATE oauth_grants_by_user SET scopes = ?, token_hash = ?, created_at = ? WHERE user_id = ? AND application_id = ? IF token_hash = ?", scopes, next, created, userID, appID, expected)
	}
	defer q.Release()
	return q.WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
}

func (r *repo) ListGrants(ctx context.Context, userID int64) ([]Grant, error) {
	var out []Grant
	iter := r.session.Query("SELECT application_id, scopes, created_at FROM oauth_grants_by_user WHERE user_id = ?", nil).WithContext(ctx).Bind(userID).Iter()
	var g Grant
	for iter.Scan(&g.ApplicationID, &g.Scopes, &g.CreatedAt) {
		out = append(out, g)
		g = Grant{}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *repo) GrantTokenHash(ctx context.Context, userID, appID int64) (string, error) {
	var th string
	q := r.session.Query("SELECT token_hash FROM oauth_grants_by_user WHERE user_id = ? AND application_id = ?", nil).
		WithContext(ctx).Bind(userID, appID)
	q.SetConsistency(gocql.Quorum)
	defer q.Release()
	err := q.Scan(&th)
	if err == gocql.ErrNotFound {
		return "", nil
	}
	return th, err
}
