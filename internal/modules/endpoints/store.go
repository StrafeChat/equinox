package endpoints

import (
	"context"
	"errors"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

type Store interface {
	// Get is a bot's endpoint, nil when it has none.
	Get(ctx context.Context, botID int64) (*Endpoint, error)
	List(ctx context.Context) ([]Endpoint, error)
	Put(ctx context.Context, e *Endpoint) error
	Delete(ctx context.Context, botID int64) error
	// SetFailing notes since when events are refused, nil for not any more. An endpoint that
	// is gone stays gone.
	SetFailing(ctx context.Context, botID int64, since *time.Time) error

	AddDelivery(ctx context.Context, botID int64, d *Delivery) error
	// Deliveries is the newest ones, newest first.
	Deliveries(ctx context.Context, botID int64, limit int) ([]Delivery, error)
}

type store struct{ session gocqlx.Session }

func NewStore(session gocqlx.Session) Store { return &store{session: session} }

func (s *store) cql(ctx context.Context, stmt string, args ...any) *gocql.Query {
	return s.session.Session.Query(stmt, args...).WithContext(ctx)
}

const columns = "bot_id, application_id, url, events, failing_since, updated_at"

func (e *Endpoint) fields() []any {
	return []any{&e.BotID, &e.ApplicationID, &e.URL, &e.Events, &e.FailingSince, &e.UpdatedAt}
}

func (s *store) Get(ctx context.Context, botID int64) (*Endpoint, error) {
	var e Endpoint
	err := s.cql(ctx, "SELECT "+columns+" FROM bot_endpoints WHERE bot_id = ?", botID).Scan(e.fields()...)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	return &e, err
}

func (s *store) List(ctx context.Context) ([]Endpoint, error) {
	iter := s.cql(ctx, "SELECT "+columns+" FROM bot_endpoints").Iter()
	var out []Endpoint
	for {
		var e Endpoint
		if !iter.Scan(e.fields()...) {
			return out, iter.Close()
		}
		out = append(out, e)
	}
}

func (s *store) Put(ctx context.Context, e *Endpoint) error {
	return s.cql(ctx, "INSERT INTO bot_endpoints ("+columns+") VALUES (?, ?, ?, ?, ?, ?)",
		e.BotID, e.ApplicationID, e.URL, e.Events, e.FailingSince, e.UpdatedAt).Exec()
}

func (s *store) Delete(ctx context.Context, botID int64) error {
	return s.cql(ctx, "DELETE FROM bot_endpoints WHERE bot_id = ?", botID).Exec()
}

func (s *store) SetFailing(ctx context.Context, botID int64, since *time.Time) error {
	_, err := s.cql(ctx, "UPDATE bot_endpoints SET failing_since = ? WHERE bot_id = ? IF EXISTS", since, botID).MapScanCAS(map[string]any{})
	return err
}

func (s *store) AddDelivery(ctx context.Context, botID int64, d *Delivery) error {
	return s.cql(ctx, "INSERT INTO bot_deliveries (bot_id, id, delivery_id, kind, name, attempt, status, error, detail, ms, at, retry_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		botID, d.ID, d.DeliveryID, d.Kind, d.Name, d.Attempt, d.Status, d.Error, d.Detail, int(d.Took.Milliseconds()), d.At, d.RetryAt).Exec()
}

func (s *store) Deliveries(ctx context.Context, botID int64, limit int) ([]Delivery, error) {
	iter := s.cql(ctx, "SELECT id, delivery_id, kind, name, attempt, status, error, detail, ms, at, retry_at FROM bot_deliveries WHERE bot_id = ? LIMIT ?", botID, limit).Iter()
	out := []Delivery{}
	for {
		var d Delivery
		var ms int
		if !iter.Scan(&d.ID, &d.DeliveryID, &d.Kind, &d.Name, &d.Attempt, &d.Status, &d.Error, &d.Detail, &ms, &d.At, &d.RetryAt) {
			return out, iter.Close()
		}
		d.Took = time.Duration(ms) * time.Millisecond
		out = append(out, d)
	}
}
