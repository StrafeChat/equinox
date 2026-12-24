package auth

import (
	"context"
	"crypto/rand"
	"strconv"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
	"github.com/scylladb/gocqlx/v3/table"
)

// RecoveryCode is one single-use fallback code, stored hashed (see hashRecoveryCode) since
// the server only ever needs to compare, never show it again.
type RecoveryCode struct {
	UserID    int64     `db:"user_id"`
	CodeHash  string    `db:"code_hash"`
	UsedAt    time.Time `db:"used_at"`
	CreatedAt time.Time `db:"created_at"`
}

// WebAuthnCredentialRow is one registered passkey/security key. Credential is the
// go-webauthn library's own Credential struct, JSON-serialized whole - see the migration
// comment for why a single blob is the right shape here.
type WebAuthnCredentialRow struct {
	UserID       int64     `db:"user_id"`
	CredentialID string    `db:"credential_id"`
	Credential   []byte    `db:"credential"`
	Name         string    `db:"name"`
	CreatedAt    time.Time `db:"created_at"`
	LastUsedAt   time.Time `db:"last_used_at"`
}

type TwoFactorRepository interface {
	// GetTOTPState reads totp_enabled/totp_secret directly from Scylla, bypassing
	// CachedUserRepository entirely. This pair of columns is security state, not display
	// data: a cache-aside read racing SetTOTP's write can re-populate the cache with the
	// pre-write snapshot *after* invalidation runs, serving a stale enabled flag or secret
	// for up to the full cache TTL - the wrong direction either way (a false negative
	// locks a real code out of login; a false positive would do worse). Every login-time
	// or settings check of this pair goes through here instead of User.TOTPEnabled/
	// TOTPSecret from a cached GetByID.
	GetTOTPState(ctx context.Context, userID int64) (enabled bool, secretCiphertext string, err error)

	// BeginFactorChange serializes changes to an account's factors and recovery
	// codes across instances of the API. Use the returned context until release.
	BeginFactorChange(ctx context.Context, userID int64) (context.Context, func(), error)
	// CreateRecoveryCodes replaces the set as one mutation. An empty set
	// retires all codes. Callers changing the set hold the factor lock.
	CreateRecoveryCodes(ctx context.Context, userID int64, hashes []string) error
	CountUnusedRecoveryCodes(ctx context.Context, userID int64) (int, error)
	ConsumeRecoveryCode(ctx context.Context, userID int64, codeHash string) (bool, error)

	CreateWebAuthnCredential(ctx context.Context, row *WebAuthnCredentialRow) error
	ListWebAuthnCredentials(ctx context.Context, userID int64) ([]WebAuthnCredentialRow, error)
	GetWebAuthnCredential(ctx context.Context, userID int64, credentialID string) (*WebAuthnCredentialRow, error)
	UpdateWebAuthnCredential(ctx context.Context, previous WebAuthnCredentialRow, credential []byte, lastUsedAt time.Time) error
	DeleteWebAuthnCredential(ctx context.Context, userID int64, credentialID string) error

	// DeleteAllForUser drops every recovery code and passkey of a deleted account.
	DeleteAllForUser(ctx context.Context, userID int64) error
}

var recoveryCodesTable = table.New(table.Metadata{
	Name:    "recovery_codes_by_user",
	Columns: []string{"user_id", "code_hash", "used_at", "created_at"},
	PartKey: []string{"user_id"},
	SortKey: []string{"code_hash"},
})

var webauthnCredentialsTable = table.New(table.Metadata{
	Name:    "webauthn_credentials_by_user",
	Columns: []string{"user_id", "credential_id", "credential", "name", "created_at", "last_used_at"},
	PartKey: []string{"user_id"},
	SortKey: []string{"credential_id"},
})

type scyllaTwoFactorRepo struct {
	session gocqlx.Session
}

func NewTwoFactorRepository(session gocqlx.Session) TwoFactorRepository {
	return &scyllaTwoFactorRepo{session: session}
}

func (r *scyllaTwoFactorRepo) GetTOTPState(ctx context.Context, userID int64) (bool, string, error) {
	var enabled bool
	var secret string
	q := r.session.Session.Query("SELECT totp_enabled, totp_secret FROM users WHERE id = ?", userID).WithContext(ctx)
	defer q.Release()
	if err := q.Scan(&enabled, &secret); err != nil {
		if err == gocql.ErrNotFound {
			return false, "", nil
		}
		return false, "", err
	}
	return enabled, secret, nil
}

// Factor changes touch three partitions. Serialize the decision on the shared
// auth store, even when each region uses its own Redis. Bound the work well
// inside the expiry and only release our own claim.
func (r *scyllaTwoFactorRepo) BeginFactorChange(ctx context.Context, userID int64) (context.Context, func(), error) {
	const namespace = "mfa:settings"
	key := strconv.FormatInt(userID, 10)
	owner := make([]byte, 16)
	if _, err := rand.Read(owner); err != nil {
		return nil, nil, err
	}
	work, cancel := context.WithTimeout(ctx, 15*time.Second)
	ok, err := r.session.Session.Query(
		"INSERT INTO auth_ephemeral_state (namespace, key, value) VALUES (?, ?, ?) IF NOT EXISTS USING TTL 60",
		namespace, key, owner,
	).WithContext(work).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil || !ok {
		cancel()
		if err == nil {
			err = ErrFactorChangeBusy
		}
		return nil, nil, err
	}
	return work, func() {
		cancel()
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		_, _ = r.session.Session.Query(
			"DELETE FROM auth_ephemeral_state WHERE namespace = ? AND key = ? IF value = ?",
			namespace, key, owner,
		).WithContext(cleanup).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	}, nil
}

func (r *scyllaTwoFactorRepo) CreateRecoveryCodes(ctx context.Context, userID int64, hashes []string) error {
	// Delete only the previous keys, since a partition tombstone in the same
	// batch would also cover the new rows. All mutations share one partition.
	iter := r.session.Session.Query("SELECT code_hash FROM recovery_codes_by_user WHERE user_id = ?", userID).
		WithContext(ctx).Consistency(gocql.Serial).Iter()
	b := r.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx).DefaultTimestamp(false)
	var old string
	for iter.Scan(&old) {
		b.Query("DELETE FROM recovery_codes_by_user WHERE user_id = ? AND code_hash = ? IF EXISTS", userID, old)
	}
	if err := iter.Close(); err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, h := range hashes {
		b.Query("INSERT INTO recovery_codes_by_user (user_id, code_hash, created_at) VALUES (?, ?, ?) IF NOT EXISTS", userID, h, now)
	}
	if len(b.Entries) == 0 {
		return nil
	}
	applied, result, err := r.session.Session.MapExecuteBatchCAS(b, map[string]any{})
	if result != nil {
		_ = result.Close()
	}
	if err != nil {
		return err
	}
	if !applied {
		return ErrFactorChangeBusy
	}
	return nil
}

func (r *scyllaTwoFactorRepo) CountUnusedRecoveryCodes(ctx context.Context, userID int64) (int, error) {
	stmt, names := recoveryCodesTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(userID).Iter()
	defer iter.Close()

	count := 0
	var row RecoveryCode
	for iter.StructScan(&row) {
		if row.UsedAt.IsZero() {
			count++
		}
	}
	return count, iter.Close()
}

// ConsumeRecoveryCode requires a live issuance record and an unused code in
// the same lightweight transaction. Rotation and removal invalidate old rows.
func (r *scyllaTwoFactorRepo) ConsumeRecoveryCode(ctx context.Context, userID int64, codeHash string) (bool, error) {
	q := r.session.Session.Query(
		"UPDATE recovery_codes_by_user SET used_at = ? WHERE user_id = ? AND code_hash = ? IF created_at != null AND used_at = null",
		time.Now().UTC(), userID, codeHash,
	).WithContext(ctx)
	defer q.Release()
	applied, err := q.MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	return applied, nil
}

func (r *scyllaTwoFactorRepo) CreateWebAuthnCredential(ctx context.Context, row *WebAuthnCredentialRow) error {
	row.CreatedAt = time.Now().UTC()
	q := r.session.Session.Query(
		"INSERT INTO webauthn_credentials_by_user (user_id, credential_id, credential, name, created_at) VALUES (?, ?, ?, ?, ?) IF NOT EXISTS",
		row.UserID, row.CredentialID, row.Credential, row.Name, row.CreatedAt,
	).WithContext(ctx)
	return applyCredentialChange(q, ErrInvalidWebAuthnResponse)
}

func (r *scyllaTwoFactorRepo) ListWebAuthnCredentials(ctx context.Context, userID int64) ([]WebAuthnCredentialRow, error) {
	stmt, names := webauthnCredentialsTable.Select()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	iter := q.Bind(userID).Iter()
	defer iter.Close()

	var out []WebAuthnCredentialRow
	var row WebAuthnCredentialRow
	for iter.StructScan(&row) {
		out = append(out, row)
	}
	return out, iter.Close()
}

func (r *scyllaTwoFactorRepo) GetWebAuthnCredential(ctx context.Context, userID int64, credentialID string) (*WebAuthnCredentialRow, error) {
	var row WebAuthnCredentialRow
	stmt, names := webauthnCredentialsTable.Get()
	q := r.session.Query(stmt, names).WithContext(ctx)
	defer q.Release()
	if err := q.Bind(userID, credentialID).Get(&row); err != nil {
		if err == gocql.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (r *scyllaTwoFactorRepo) UpdateWebAuthnCredential(ctx context.Context, previous WebAuthnCredentialRow, credential []byte, lastUsedAt time.Time) error {
	// A concurrent login may have advanced the counter, or the account
	// holder may have removed this passkey since assertion validation.
	q := r.session.Session.Query(
		"UPDATE webauthn_credentials_by_user SET credential = ?, last_used_at = ? WHERE user_id = ? AND credential_id = ? IF credential = ?",
		credential, lastUsedAt, previous.UserID, previous.CredentialID, previous.Credential,
	).WithContext(ctx)
	return applyCredentialChange(q, ErrInvalidWebAuthnResponse)
}

func (r *scyllaTwoFactorRepo) DeleteWebAuthnCredential(ctx context.Context, userID int64, credentialID string) error {
	q := r.session.Session.Query(
		"DELETE FROM webauthn_credentials_by_user WHERE user_id = ? AND credential_id = ? IF EXISTS",
		userID, credentialID,
	).WithContext(ctx)
	return applyCredentialChange(q, ErrWebAuthnCredentialNotFound)
}

// Keep registration, counter changes and removal in the same Scylla
// lightweight transaction order, including across API replicas.
func applyCredentialChange(q *gocql.Query, conflict error) error {
	defer q.Release()
	applied, err := q.MapScanCAS(map[string]interface{}{})
	if err != nil {
		return err
	}
	if !applied {
		return conflict
	}
	return nil
}
