package botstats

import (
	"context"
	"time"

	"github.com/scylladb/gocqlx/v3"
)

// Row is one total. Day is YYYY-MM-DD, UTC.
type Row struct {
	BotID  int64
	Day    string
	Kind   string
	Name   string
	Writer string
	Count  int64
}

type Store interface {
	Put(ctx context.Context, r *Row) error
	// Since is every total of a bot from a day on.
	Since(ctx context.Context, botID int64, day string) ([]Row, error)
	// Bots is the bot account of every application here.
	Bots(ctx context.Context) ([]int64, error)
}

type store struct{ session gocqlx.Session }

func NewStore(session gocqlx.Session) Store { return &store{session: session} }

func (s *store) Put(ctx context.Context, r *Row) error {
	return s.session.Session.Query("INSERT INTO bot_stats (bot_id, day, kind, name, writer, count) VALUES (?, ?, ?, ?, ?, ?)",
		r.BotID, r.Day, r.Kind, r.Name, r.Writer, r.Count).WithContext(ctx).Exec()
}

func (s *store) Since(ctx context.Context, botID int64, day string) ([]Row, error) {
	iter := s.session.Session.Query("SELECT day, kind, name, writer, count FROM bot_stats WHERE bot_id = ? AND day >= ?", botID, day).WithContext(ctx).Iter()
	var out []Row
	r := Row{BotID: botID}
	var at time.Time
	for iter.Scan(&at, &r.Kind, &r.Name, &r.Writer, &r.Count) {
		r.Day = dayOf(at)
		out = append(out, r)
	}
	return out, iter.Close()
}

func (s *store) Bots(ctx context.Context) ([]int64, error) {
	iter := s.session.Session.Query("SELECT bot_user_id FROM applications").WithContext(ctx).Iter()
	var out []int64
	var bot int64
	for iter.Scan(&bot) {
		if bot != 0 {
			out = append(out, bot)
		}
		bot = 0
	}
	return out, iter.Close()
}
