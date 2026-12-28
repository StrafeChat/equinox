// Package export is a person's copy of what this instance holds about their account: a zip of
// JSON files with an HTML index (archive.go), built while it is being downloaded.
//
// Nothing is kept on the server. Asking for an export (POST /users/@me/export) takes the
// person's password and answers with a ticket: a link that works once, for TicketTTL. The
// archive is read from the database and written straight to that one response, so there is no
// finished copy to leak, expire or clean up.
//
// The server cannot read end-to-end encrypted messages, so they are only counted. A signed-in
// device makes that part itself, from its own ciphertexts (encrypted.go) and its own keys.
package export

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

const (
	// TicketTTL is how long a download link waits to be used.
	TicketTTL = 5 * time.Minute
	// maxRunning is how many archives one API process builds at a time. Each reads every
	// room its owner is in.
	maxRunning = 4

	ticketNamespace = "export:ticket"
)

var (
	// ErrTicket is a download link that was used, has expired, or never existed.
	ErrTicket = errors.New("this download link has already been used or has expired; ask for a new export in your settings")
	// ErrBusy is an instance already building as many archives as it takes on at once.
	ErrBusy = errors.New("too many exports are being made right now; try again in a minute")
)

// Ticket is what a download link stands for.
type Ticket struct {
	UserID    int64 `json:"user_id,string"`
	SessionID int64 `json:"session_id,string"`
	// Files is whether uploaded files go in the archive, or only their addresses.
	Files bool `json:"files"`
}

// Tickets stores single-use values: the cluster's durable state when the instance runs on it,
// Redis otherwise.
type Tickets interface {
	Put(ctx context.Context, namespace, key string, val []byte, ttl time.Duration) error
	Take(ctx context.Context, namespace, key string) ([]byte, bool, error)
}

type redisTickets struct {
	rdb    *redis.Client
	prefix string
}

func (r redisTickets) Put(ctx context.Context, namespace, key string, val []byte, ttl time.Duration) error {
	return r.rdb.Set(ctx, r.prefix+namespace+":"+key, val, ttl).Err()
}

func (r redisTickets) Take(ctx context.Context, namespace, key string) ([]byte, bool, error) {
	val, err := r.rdb.GetDel(ctx, r.prefix+namespace+":"+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	return val, err == nil, err
}

// NewTickets picks where tickets live.
func NewTickets(rdb *redis.Client, prefix string) Tickets {
	if state := cluster.ScyllaAuthStateAuthority(); state != nil {
		return state
	}
	return redisTickets{rdb, prefix}
}

// StepUpFunc re-authenticates a session's person (auth.Service.StepUp).
type StepUpFunc func(ctx context.Context, u *auth.User, in auth.StepUpInput) (*auth.User, error)

// Service issues tickets and redeems them for an archive.
type Service struct {
	src     Sources
	tickets Tickets
	stepUp  StepUpFunc
	// notify writes to the person from the instance's official account.
	notify func(ctx context.Context, userID int64, text string) error
	slots  chan struct{}
	now    func() time.Time
}

// NewService wires the exporter.
func NewService(src Sources, tickets Tickets,
	stepUp StepUpFunc,
	notify func(ctx context.Context, userID int64, text string) error) *Service {
	return &Service{src: src, tickets: tickets, stepUp: stepUp, notify: notify, slots: make(chan struct{}, maxRunning), now: time.Now}
}

// Input is the body of POST /users/@me/export.
type Input struct {
	Password     string          `json:"password"`
	Code         string          `json:"code"`
	RecoveryCode string          `json:"recovery_code"`
	Passkey      json.RawMessage `json:"passkey"`
	Files        bool            `json:"files"`
}

// Request re-authenticates the person and returns a download ticket. They are told by the
// instance's official account, which reaches every device they have, now or when it is next
// opened: someone who got hold of their password should not do this unseen.
func (s *Service) Request(ctx context.Context, u *auth.User, sess *auth.Session, in Input) (string, time.Time, error) {
	if _, err := s.stepUp(ctx, u, auth.StepUpInput{Password: in.Password, Code: in.Code, RecoveryCode: in.RecoveryCode, Passkey: in.Passkey}); err != nil {
		return "", time.Time{}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	val, err := json.Marshal(Ticket{UserID: u.ID, SessionID: sess.SessionID, Files: in.Files})
	if err != nil {
		return "", time.Time{}, err
	}
	now := s.now().UTC()
	if err := s.tickets.Put(ctx, ticketNamespace, ticketKey(token), val, TicketTTL); err != nil {
		return "", time.Time{}, err
	}
	text := fmt.Sprintf("A copy of your account's data was requested on %s, from %s. If that was you, there is nothing to do. "+
		"If it was not, change your password and sign out your other devices in Settings.",
		now.Format("2 January 2006 at 15:04 UTC"), deviceLabel(sess.UserAgent))
	if err := s.notify(ctx, u.ID, text); err != nil {
		logger.Err("export", err, map[string]any{"stage": "notice", "user_id": u.ID})
	}
	return token, now.Add(TicketTTL), nil
}

// ticketKey is what a ticket is stored under: its hash, so reading the store gives no link.
func ticketKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Redeem uses a ticket up and returns the account it is for. The session that asked must still
// be signed in: signing out everywhere also stops a download that has not begun. release must
// be called once the archive is done.
func (s *Service) Redeem(ctx context.Context, token string) (u *auth.User, t *Ticket, release func(), err error) {
	// The slot first: a busy server must not cost someone their link.
	select {
	case s.slots <- struct{}{}:
	default:
		return nil, nil, nil, ErrBusy
	}
	free := func() { <-s.slots }
	defer func() {
		if err != nil {
			free()
		}
	}()
	val, ok, err := s.tickets.Take(ctx, ticketNamespace, ticketKey(token))
	if err != nil {
		return nil, nil, nil, err
	}
	t = &Ticket{}
	if !ok || json.Unmarshal(val, t) != nil {
		return nil, nil, nil, ErrTicket
	}
	sess, err := s.src.Sessions.GetByUserSession(ctx, t.UserID, t.SessionID)
	if err != nil {
		return nil, nil, nil, err
	}
	if sess == nil || !sess.RevokedAt.IsZero() || !sess.ExpiresAt.After(s.now()) {
		return nil, nil, nil, ErrTicket
	}
	u, err = s.src.Users.GetByID(ctx, t.UserID)
	if err != nil {
		return nil, nil, nil, err
	}
	if u == nil {
		return nil, nil, nil, ErrTicket
	}
	return u, t, free, nil
}

// deviceLabel names a session's device well enough to recognise it ("Firefox on Linux").
func deviceLabel(ua string) string {
	pick := func(pairs ...string) string {
		for i := 0; i < len(pairs); i += 2 {
			if strings.Contains(ua, pairs[i]) {
				return pairs[i+1]
			}
		}
		return ""
	}
	// Order matters: Edge and Opera also say Chrome, everything but Firefox says Safari, and
	// Android says Linux.
	app := pick("Electron", "the desktop app", "Edg/", "Edge", "OPR/", "Opera", "Firefox/", "Firefox", "Chrome/", "Chrome", "Safari/", "Safari", "okhttp", "the mobile app")
	system := pick("Android", "Android", "iPhone", "iPhone", "iPad", "iPad", "Windows", "Windows", "Mac OS X", "macOS", "Linux", "Linux")
	switch {
	case app != "" && system != "":
		return app + " on " + system
	case app != "" || system != "":
		return app + system
	}
	return "one of your devices"
}
