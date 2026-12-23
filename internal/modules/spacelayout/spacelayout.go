// Package spacelayout keeps how a person has arranged their spaces list - the rail order,
// their space order and their folders - so every client they sign in to shows the same
// list. One document per account, written whole by whichever client changed it and pushed
// to the account's other sessions as USER_SPACE_LAYOUT_UPDATE.
//
// It is the person's own arrangement and nothing else: no space contents, no other
// people. The server checks its shape and size, not its meaning - ids that name spaces the
// person has left are harmless and clients prune them.
package spacelayout

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gocql/gocql"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// EventUpdate goes to the account's own sessions when any of them saves a layout.
const EventUpdate = "USER_SPACE_LAYOUT_UPDATE"

// Limits: generous for real use, small enough that one row stays a few tens of KB.
const (
	maxRail          = 600
	maxOrder         = 600
	maxFolders       = 100
	maxFolderSpaces  = 200
	maxIDLen         = 80
	maxNameLen       = 100
	maxColorLen      = 32
	maxIconLen       = 64
	maxEncodedLayout = 128 * 1024
)

// Folder is one folder in the rail.
type Folder struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Color         string   `json:"color,omitempty"`
	Icon          string   `json:"icon,omitempty"`
	UseSpaceIcons bool     `json:"use_space_icons,omitempty"`
	SpaceIDs      []string `json:"space_ids"`
	Order         int      `json:"order"`
}

// Layout is the whole document. Rail mixes space and folder ids in display order; Order is
// the person's order of their spaces.
type Layout struct {
	Rail    []string `json:"rail"`
	Order   []string `json:"order"`
	Folders []Folder `json:"folders"`
}

var errInvalid = errors.New("invalid space layout")

func validID(s string) bool {
	if s == "" || len(s) > maxIDLen {
		return false
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func validIDs(ids []string, max int) bool {
	if len(ids) > max {
		return false
	}
	for _, id := range ids {
		if !validID(id) {
			return false
		}
	}
	return true
}

func (l *Layout) validate() error {
	if !validIDs(l.Rail, maxRail) || !validIDs(l.Order, maxOrder) || len(l.Folders) > maxFolders {
		return errInvalid
	}
	for i := range l.Folders {
		f := &l.Folders[i]
		f.Name = strings.TrimSpace(f.Name)
		if !validID(f.ID) || !utf8.ValidString(f.Name) || utf8.RuneCountInString(f.Name) > maxNameLen ||
			len(f.Color) > maxColorLen || len(f.Icon) > maxIconLen || !validIDs(f.SpaceIDs, maxFolderSpaces) {
			return errInvalid
		}
	}
	if l.Rail == nil {
		l.Rail = []string{}
	}
	if l.Order == nil {
		l.Order = []string{}
	}
	if l.Folders == nil {
		l.Folders = []Folder{}
	}
	for i := range l.Folders {
		if l.Folders[i].SpaceIDs == nil {
			l.Folders[i].SpaceIDs = []string{}
		}
	}
	return nil
}

// Handler serves GET and PUT /users/@me/space-layout.
type Handler struct {
	session gocqlx.Session
	redis   *redis.Client
	region  string
}

func NewHandler(session gocqlx.Session, rdb *redis.Client, region string) *Handler {
	return &Handler{session: session, redis: rdb, region: region}
}

type reply struct {
	Layout    *Layout    `json:"layout"`
	UpdatedAt *time.Time `json:"updated_at"`
}

// Load is userID's arrangement of their spaces, nil when they never made one.
func Load(ctx context.Context, session gocqlx.Session, userID int64) (*Layout, error) {
	r, err := (&Handler{session: session}).load(ctx, userID)
	if err != nil {
		return nil, err
	}
	return r.Layout, nil
}

func (h *Handler) load(ctx context.Context, userID int64) (*reply, error) {
	var raw string
	var at time.Time
	err := h.session.Session.Query("SELECT layout, updated_at FROM user_space_layout WHERE user_id = ?", userID).
		WithContext(ctx).Scan(&raw, &at)
	if errors.Is(err, gocql.ErrNotFound) {
		return &reply{}, nil
	}
	if err != nil {
		return nil, err
	}
	var l Layout
	if json.Unmarshal([]byte(raw), &l) != nil {
		return &reply{}, nil
	}
	return &reply{Layout: &l, UpdatedAt: &at}, nil
}

// Get is GET /users/@me/space-layout: { layout, updated_at }, both null before the first save.
func (h *Handler) Get(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	out, err := h.load(c.Context(), u.ID)
	if err != nil {
		logger.Err("spacelayout", err, map[string]any{"user_id": u.ID})
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	return c.JSON(out)
}

// Put is PUT /users/@me/space-layout with a whole Layout. The newest write wins.
func (h *Handler) Put(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if len(c.Body()) > maxEncodedLayout {
		return c.Status(fiber.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": "space layout too large"})
	}
	var l Layout
	if err := json.Unmarshal(c.Body(), &l); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if err := l.validate(); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}
	// Re-encoded from the typed value, so only the known fields are ever stored.
	encoded, err := json.Marshal(&l)
	if err != nil || len(encoded) > maxEncodedLayout {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid space layout"})
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	if err := h.session.Session.Query("INSERT INTO user_space_layout (user_id, layout, updated_at) VALUES (?, ?, ?)",
		u.ID, string(encoded), at).WithContext(c.Context()).Exec(); err != nil {
		logger.Err("spacelayout", err, map[string]any{"user_id": u.ID})
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
	out := &reply{Layout: &l, UpdatedAt: &at}
	stargate.PublishToUser(c.Context(), h.redis, u.ID, EventUpdate, out, h.region)
	return c.JSON(out)
}
