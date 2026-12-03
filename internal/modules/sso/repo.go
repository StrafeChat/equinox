package sso

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// Identity is one provider identity and the account it belongs to (migration 059). UserID is 0
// for a blocked identity: one whose account an administrator deleted after banning it.
type Identity struct {
	Issuer   string    `db:"issuer"`
	Subject  string    `db:"subject"`
	UserID   int64     `db:"user_id"`
	LinkedAt time.Time `db:"linked_at"`
	Blocked  bool      `db:"blocked"`
}

// Repository stores which identity belongs to which account. Claim is the only way an
// identity gets an owner, and it is a compare-and-set, so two accounts can never both hold one.
type Repository interface {
	Get(ctx context.Context, issuer, subject string) (*Identity, error)
	ListByUser(ctx context.Context, userID int64) ([]Identity, error)
	// Claim gives the identity to userID if nobody holds it, and returns what is there
	// afterwards: userID's own row when the claim was made (or was already its own), another
	// account's, or a blocked one.
	Claim(ctx context.Context, issuer, subject string, userID int64, now time.Time) (*Identity, error)
	// Release drops the identity if userID holds it.
	Release(ctx context.Context, issuer, subject string, userID int64) error
	// Block drops userID's hold on the identity and keeps it claimed by nobody.
	Block(ctx context.Context, issuer, subject string, userID int64) error
}

type scyllaRepo struct{ session gocqlx.Session }

// NewRepository is the Scylla repository.
func NewRepository(session gocqlx.Session) Repository { return &scyllaRepo{session: session} }

func (r *scyllaRepo) Get(ctx context.Context, issuer, subject string) (*Identity, error) {
	var id Identity
	err := r.session.Session.Query("SELECT issuer, subject, user_id, linked_at, blocked FROM sso_identities WHERE issuer = ? AND subject = ?",
		issuer, subject).WithContext(ctx).Scan(&id.Issuer, &id.Subject, &id.UserID, &id.LinkedAt, &id.Blocked)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (r *scyllaRepo) ListByUser(ctx context.Context, userID int64) ([]Identity, error) {
	iter := r.session.Session.Query("SELECT issuer, subject, linked_at FROM sso_identities_by_user WHERE user_id = ?", userID).WithContext(ctx).Iter()
	var out []Identity
	var id Identity
	for iter.Scan(&id.Issuer, &id.Subject, &id.LinkedAt) {
		id.UserID = userID
		out = append(out, id)
	}
	return out, iter.Close()
}

func (r *scyllaRepo) Claim(ctx context.Context, issuer, subject string, userID int64, now time.Time) (*Identity, error) {
	existing := map[string]interface{}{}
	applied, err := r.session.Session.Query(
		"INSERT INTO sso_identities (issuer, subject, user_id, linked_at, blocked) VALUES (?, ?, ?, ?, false) IF NOT EXISTS",
		issuer, subject, userID, now).WithContext(ctx).MapScanCAS(existing)
	if err != nil {
		return nil, err
	}
	if !applied {
		got := &Identity{Issuer: issuer, Subject: subject}
		got.UserID, _ = existing["user_id"].(int64)
		got.Blocked, _ = existing["blocked"].(bool)
		got.LinkedAt, _ = existing["linked_at"].(time.Time)
		return got, nil
	}
	if err := r.session.Session.Query("INSERT INTO sso_identities_by_user (user_id, issuer, subject, linked_at) VALUES (?, ?, ?, ?)",
		userID, issuer, subject, now).WithContext(ctx).Exec(); err != nil {
		return nil, err
	}
	return &Identity{Issuer: issuer, Subject: subject, UserID: userID, LinkedAt: now}, nil
}

func (r *scyllaRepo) Release(ctx context.Context, issuer, subject string, userID int64) error {
	if err := r.session.Session.Query("DELETE FROM sso_identities WHERE issuer = ? AND subject = ? IF user_id = ?",
		issuer, subject, userID).WithContext(ctx).Exec(); err != nil {
		return err
	}
	return r.session.Session.Query("DELETE FROM sso_identities_by_user WHERE user_id = ? AND issuer = ? AND subject = ?",
		userID, issuer, subject).WithContext(ctx).Exec()
}

func (r *scyllaRepo) Block(ctx context.Context, issuer, subject string, userID int64) error {
	if err := r.session.Session.Query("UPDATE sso_identities SET blocked = true, user_id = 0 WHERE issuer = ? AND subject = ? IF user_id = ?",
		issuer, subject, userID).WithContext(ctx).Exec(); err != nil {
		return err
	}
	return r.session.Session.Query("DELETE FROM sso_identities_by_user WHERE user_id = ? AND issuer = ? AND subject = ?",
		userID, issuer, subject).WithContext(ctx).Exec()
}

// MemoryRepository is a Repository for tests.
type MemoryRepository struct {
	mu sync.Mutex
	m  map[[2]string]Identity
}

func NewMemoryRepository() *MemoryRepository { return &MemoryRepository{m: map[[2]string]Identity{}} }

func (m *MemoryRepository) Get(_ context.Context, issuer, subject string) (*Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.m[[2]string{issuer, subject}]; ok {
		return &id, nil
	}
	return nil, nil
}

func (m *MemoryRepository) ListByUser(_ context.Context, userID int64) ([]Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Identity
	for _, id := range m.m {
		if id.UserID == userID && !id.Blocked {
			out = append(out, id)
		}
	}
	return out, nil
}

func (m *MemoryRepository) Claim(_ context.Context, issuer, subject string, userID int64, now time.Time) (*Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{issuer, subject}
	if id, ok := m.m[k]; ok {
		return &id, nil
	}
	id := Identity{Issuer: issuer, Subject: subject, UserID: userID, LinkedAt: now}
	m.m[k] = id
	return &id, nil
}

func (m *MemoryRepository) Release(_ context.Context, issuer, subject string, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{issuer, subject}
	if id, ok := m.m[k]; ok && id.UserID == userID {
		delete(m.m, k)
	}
	return nil
}

func (m *MemoryRepository) Block(_ context.Context, issuer, subject string, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{issuer, subject}
	if id, ok := m.m[k]; ok && id.UserID == userID {
		id.UserID, id.Blocked = 0, true
		m.m[k] = id
	}
	return nil
}
