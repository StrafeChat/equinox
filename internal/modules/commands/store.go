package commands

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// Kinds of interaction, numbered like Discord's.
const (
	KindCommand      = 2
	KindComponent    = 3
	KindAutocomplete = 4
	KindForm         = 5
)

// States of an interaction.
const (
	stateOpen     = 0
	stateDeferred = 1
	stateAnswered = 2
)

const (
	// Lifetime is how long a bot may answer and follow up.
	Lifetime         = 15 * time.Minute
	completeLifetime = time.Minute
)

// Interaction is one use of a command. At the instance of a person using another instance's bot
// it only says whose answers to take: BotID is the bot's shadow then, and the rest is kept
// where the bot runs. There Peer and PeerID name the person's instance and its interaction.
type Interaction struct {
	ID          int64
	Kind        int
	BotID       int64
	UserID      int64
	RoomID      int64
	CommandType int
	CommandName string
	Peer        string
	PeerID      int64
	Ticket      string
	State       int
	Ephemeral   bool
	MessageID   int64
	// SourceID is the message with the button or menu used, or that a form was opened from;
	// SourceEphemeral says only the person sees it. A form opened by a command has none.
	SourceID        int64
	SourceEphemeral bool
	CreatedAt       time.Time
}

// Store keeps commands and interactions.
type Store interface {
	ListCommands(ctx context.Context, appID int64) ([]Command, error)
	PutCommand(ctx context.Context, c *Command) error
	DeleteCommand(ctx context.Context, appID, commandID int64) error

	PutInteraction(ctx context.Context, i *Interaction) error
	GetInteraction(ctx context.Context, interactionID int64) (*Interaction, error)
	// Advance moves an interaction on from a state, false when it was not in it.
	Advance(ctx context.Context, interactionID int64, from, to int, ephemeral bool) (bool, error)
	SetMessage(ctx context.Context, interactionID, messageID int64) error
	// SealKey is the instance's sealing key, made the first time it is asked for.
	SealKey(ctx context.Context) ([]byte, error)
}

type store struct{ session gocqlx.Session }

func NewStore(session gocqlx.Session) Store { return &store{session: session} }

func (r *store) cql(ctx context.Context, stmt string, args ...any) *gocql.Query {
	return r.session.Session.Query(stmt, args...).WithContext(ctx)
}

func (r *store) ListCommands(ctx context.Context, appID int64) ([]Command, error) {
	iter := r.cql(ctx, "SELECT id, type, name, definition, version, created_at, updated_at FROM application_commands WHERE application_id = ?", appID).Iter()
	var out []Command
	var bad error
	for {
		c := Command{ApplicationID: appID}
		var raw string
		if !iter.Scan(&c.ID, &c.Type, &c.Name, &raw, &c.Version, &c.CreatedAt, &c.UpdatedAt) {
			return out, errors.Join(iter.Close(), bad)
		}
		if err := json.Unmarshal([]byte(raw), &c.Definition); err != nil {
			bad = err
			continue
		}
		out = append(out, c)
	}
}

func (r *store) PutCommand(ctx context.Context, c *Command) error {
	raw, err := json.Marshal(c.Definition)
	if err != nil {
		return err
	}
	return r.cql(ctx, "INSERT INTO application_commands (application_id, id, type, name, definition, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		c.ApplicationID, c.ID, c.Type, c.Name, string(raw), c.Version, c.CreatedAt, c.UpdatedAt).Exec()
}

func (r *store) DeleteCommand(ctx context.Context, appID, commandID int64) error {
	return r.cql(ctx, "DELETE FROM application_commands WHERE application_id = ? AND id = ?", appID, commandID).Exec()
}

func (r *store) PutInteraction(ctx context.Context, i *Interaction) error {
	ttl := Lifetime + time.Minute
	if i.Kind == KindAutocomplete {
		ttl = completeLifetime
	}
	return r.cql(ctx, "INSERT INTO interactions (id, kind, bot_id, user_id, room_id, command_type, command_name, peer, peer_id, ticket, state, source_id, source_ephemeral, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) USING TTL ?",
		i.ID, i.Kind, i.BotID, i.UserID, i.RoomID, i.CommandType, i.CommandName, i.Peer, i.PeerID, i.Ticket, i.State, i.SourceID, i.SourceEphemeral, i.CreatedAt, int(ttl.Seconds())).Exec()
}

func (r *store) GetInteraction(ctx context.Context, interactionID int64) (*Interaction, error) {
	i := Interaction{ID: interactionID}
	err := r.cql(ctx, "SELECT kind, bot_id, user_id, room_id, command_type, command_name, peer, peer_id, ticket, state, ephemeral, message_id, source_id, source_ephemeral, created_at FROM interactions WHERE id = ?", interactionID).
		Scan(&i.Kind, &i.BotID, &i.UserID, &i.RoomID, &i.CommandType, &i.CommandName, &i.Peer, &i.PeerID, &i.Ticket, &i.State, &i.Ephemeral, &i.MessageID, &i.SourceID, &i.SourceEphemeral, &i.CreatedAt)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &i, nil
}

func (r *store) Advance(ctx context.Context, interactionID int64, from, to int, ephemeral bool) (bool, error) {
	return r.cql(ctx, "UPDATE interactions SET state = ?, ephemeral = ? WHERE id = ? IF state = ?", to, ephemeral, interactionID, from).
		MapScanCAS(map[string]any{})
}

func (r *store) SetMessage(ctx context.Context, interactionID, messageID int64) error {
	return r.cql(ctx, "UPDATE interactions SET message_id = ? WHERE id = ?", messageID, interactionID).Exec()
}

func (r *store) SealKey(ctx context.Context) ([]byte, error) {
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, err
	}
	var key []byte
	read := func() error { return r.cql(ctx, "SELECT key FROM interaction_keys WHERE id = 1").Scan(&key) }
	if err := read(); err == nil || !errors.Is(err, gocql.ErrNotFound) {
		return key, err
	}
	was := map[string]any{}
	made, err := r.cql(ctx, "INSERT INTO interaction_keys (id, key) VALUES (1, ?) IF NOT EXISTS", fresh).MapScanCAS(was)
	if err != nil || made {
		return fresh, err
	}
	key, _ = was["key"].([]byte)
	return key, nil
}
