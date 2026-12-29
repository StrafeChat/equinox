package games

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/gocql/gocql"
	"github.com/redis/go-redis/v9"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Recent activity is the games an account played in the last RecentWindow, on its profile.
// It is new data the instance keeps, so it is opt-in (off until the account turns it on, and
// turning it off deletes it), it holds only a game's name and when it was last played, it
// is written only while the account shares what it plays and is not invisible, and it is
// shown only to the people who would see the account's live activity: friends and people
// it shares a space with. Bots neither have it nor read it.

const (
	// RecentWindow is how long a game stays: every write carries this TTL (the table's
	// default too), so a game drops off RecentWindow after it was last seen running.
	RecentWindow = 14 * 24 * time.Hour
	// MaxRecentGames bounds the distinct games kept per account; a new one past it is not
	// recorded until an old one expires (a person does not play 50 games in two weeks).
	MaxRecentGames = 50
	// MaxShownGames is how many a profile lists, most recent first.
	MaxShownGames = 20

	remoteCacheTTL = 5 * time.Minute
	enrichTimeout  = 4 * time.Second
)

// Played is one game in an account's recent activity (times are unix ms).
type Played struct {
	Name         string `json:"name"`
	StartedAt    int64  `json:"started_at"`
	LastPlayedAt int64  `json:"last_played_at"`
}

// Entry is a Played as clients get it, with the game's details when this instance has them.
type Entry struct {
	Played
	Game *Details `json:"game,omitempty"`
}

// Store keeps recent activity and the per-account switch.
type Store interface {
	Enabled(ctx context.Context, userID int64) (bool, error)
	SetEnabled(ctx context.Context, userID int64, on bool) error
	List(ctx context.Context, userID int64) ([]Played, error)
	Put(ctx context.Context, userID int64, p Played) error
	Delete(ctx context.Context, userID int64, name string) error
	DeleteAll(ctx context.Context, userID int64) error
}

// ---- ScyllaDB ----------------------------------------------------------------------------

type scyllaStore struct{ session gocqlx.Session }

// NewStore is the ScyllaDB store (migration 066).
func NewStore(session gocqlx.Session) Store { return &scyllaStore{session: session} }

func (s *scyllaStore) Enabled(ctx context.Context, userID int64) (bool, error) {
	var on bool
	err := s.session.Session.Query("SELECT enabled FROM user_recent_activity_settings WHERE user_id = ?", userID).
		WithContext(ctx).Scan(&on)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	return on, err
}

func (s *scyllaStore) SetEnabled(ctx context.Context, userID int64, on bool) error {
	return s.session.Session.Query("INSERT INTO user_recent_activity_settings (user_id, enabled, updated_at) VALUES (?, ?, ?)",
		userID, on, time.Now().UTC()).WithContext(ctx).Exec()
}

func (s *scyllaStore) List(ctx context.Context, userID int64) ([]Played, error) {
	iter := s.session.Session.Query("SELECT name, started_at, last_played_at FROM user_recent_activity WHERE user_id = ? LIMIT ?",
		userID, MaxRecentGames*2).WithContext(ctx).Iter()
	var out []Played
	var p Played
	for iter.Scan(&p.Name, &p.StartedAt, &p.LastPlayedAt) {
		out = append(out, p)
	}
	return out, iter.Close()
}

func (s *scyllaStore) Put(ctx context.Context, userID int64, p Played) error {
	return s.session.Session.Query("INSERT INTO user_recent_activity (user_id, name, started_at, last_played_at) VALUES (?, ?, ?, ?) USING TTL ?",
		userID, p.Name, p.StartedAt, p.LastPlayedAt, int(RecentWindow/time.Second)).WithContext(ctx).Exec()
}

func (s *scyllaStore) Delete(ctx context.Context, userID int64, name string) error {
	return s.session.Session.Query("DELETE FROM user_recent_activity WHERE user_id = ? AND name = ?", userID, name).WithContext(ctx).Exec()
}

func (s *scyllaStore) DeleteAll(ctx context.Context, userID int64) error {
	return s.session.Session.Query("DELETE FROM user_recent_activity WHERE user_id = ?", userID).WithContext(ctx).Exec()
}

// ---- in memory (tests) ---------------------------------------------------------------------

// MemoryStore is a Store in process memory, for tests.
type MemoryStore struct {
	mu      sync.Mutex
	enabled map[int64]bool
	rows    map[int64]map[string]Played
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{enabled: map[int64]bool{}, rows: map[int64]map[string]Played{}}
}

func (m *MemoryStore) Enabled(_ context.Context, userID int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled[userID], nil
}

func (m *MemoryStore) SetEnabled(_ context.Context, userID int64, on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enabled[userID] = on
	return nil
}

func (m *MemoryStore) List(_ context.Context, userID int64) ([]Played, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Played{}
	for _, p := range m.rows[userID] {
		out = append(out, p)
	}
	return out, nil
}

func (m *MemoryStore) Put(_ context.Context, userID int64, p Played) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows[userID] == nil {
		m.rows[userID] = map[string]Played{}
	}
	m.rows[userID][p.Name] = p
	return nil
}

func (m *MemoryStore) Delete(_ context.Context, userID int64, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows[userID], name)
	return nil
}

func (m *MemoryStore) DeleteAll(_ context.Context, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, userID)
	return nil
}

// ---- the service -------------------------------------------------------------------------

// Users loads accounts.
type Users interface {
	GetByID(ctx context.Context, id int64) (*auth.User, error)
}

// Federation is what recent activity needs of the federation engine (nil when it is off):
// a remote account's is asked of its home instance, which decides for the viewer.
type Federation interface {
	FIDOf(u *auth.User) string
	ResolveFID(ctx context.Context, fid string) (userID int64, domain string, err error)
	LocalDomain() string
	Ask(ctx context.Context, domain, method, path string, body, out any) error
}

// History is recent activity: recorded by the gateway (Record), read by profiles.
type History struct {
	store  Store
	users  Users
	lookup *Lookup
	fed    Federation
	rdb    *redis.Client
	prefix string
	now    func() time.Time
}

// NewHistory wires recent activity. lookup may be nil (no game details), rdb nil (remote
// answers are not cached).
func NewHistory(store Store, users Users, lookup *Lookup, rdb *redis.Client, prefix string) *History {
	return &History{store: store, users: users, lookup: lookup, rdb: rdb, prefix: prefix, now: time.Now}
}

// SetFederation wires the federation engine in.
func (h *History) SetFederation(f Federation) { h.fed = f }

// records reports whether an account's activity may be recorded now: a local person (not a
// bot, the official account or a remote shadow) who is not invisible and turned it on.
func (h *History) records(ctx context.Context, userID int64) bool {
	u, err := h.users.GetByID(ctx, userID)
	if err != nil || u == nil || u.IsDeleted() || u.IsRemote() || u.Bot || u.System {
		return false
	}
	if u.Presence.Status == "invisible" {
		return false
	}
	on, err := h.store.Enabled(ctx, userID)
	return err == nil && on
}

// Record notes that the account is playing a (start: it just started), or still was a
// moment ago (a keepalive, or the game just ended). Every call is the same write - the
// session's start and now as last played - so they need no order. The gateway calls it off
// its connection worker; a failure is only logged.
func (h *History) Record(ctx context.Context, userID int64, a auth.Activity, start bool) {
	if h == nil || a.Name == "" || a.Type != auth.ActivityTypePlaying || !h.records(ctx, userID) {
		return
	}
	if start {
		list, err := h.store.List(ctx, userID)
		if err != nil {
			logger.Warn("games", "recent activity read failed: user_id=%d: %v", userID, err)
			return
		}
		if len(list) >= MaxRecentGames && !hasName(list, a.Name) {
			return
		}
	}
	now := h.now().UnixMilli()
	started := a.StartedAt
	if started <= 0 || started > now {
		started = now
	}
	if err := h.store.Put(ctx, userID, Played{Name: a.Name, StartedAt: started, LastPlayedAt: now}); err != nil {
		// Game names are never logged.
		logger.Warn("games", "recent activity write failed: user_id=%d: %v", userID, err)
	}
}

func hasName(list []Played, name string) bool {
	for _, p := range list {
		if p.Name == name {
			return true
		}
	}
	return false
}

// recent is a stored list made presentable: inside the window, most recent first, capped.
func (h *History) recent(list []Played) []Played {
	oldest := h.now().Add(-RecentWindow).UnixMilli()
	out := make([]Played, 0, len(list))
	for _, p := range list {
		if p.LastPlayedAt >= oldest && p.Name != "" {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastPlayedAt != out[j].LastPlayedAt {
			return out[i].LastPlayedAt > out[j].LastPlayedAt
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > MaxShownGames {
		out = out[:MaxShownGames]
	}
	return out
}

// enrich adds this instance's game details, best effort: a list never fails for want of a
// cover.
func (h *History) enrich(ctx context.Context, list []Played) []Entry {
	out := make([]Entry, len(list))
	for i, p := range list {
		out[i] = Entry{Played: p}
	}
	if !h.lookup.Enabled() || len(list) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, enrichTimeout)
	defer cancel()
	names := make([]string, len(list))
	for i, p := range list {
		names[i] = p.Name
	}
	found, _ := h.lookup.Find(ctx, names)
	for i := range out {
		out[i].Game = found[out[i].Name]
	}
	return out
}

// Mine is the owner's own view: the switch, and the list whether or not anyone else sees it.
func (h *History) Mine(ctx context.Context, u *auth.User) (bool, []Entry, error) {
	on, err := h.store.Enabled(ctx, u.ID)
	if err != nil {
		return false, nil, err
	}
	if !on {
		return false, []Entry{}, nil
	}
	list, err := h.store.List(ctx, u.ID)
	if err != nil {
		return true, nil, err
	}
	return true, h.enrich(ctx, h.recent(list)), nil
}

// SetEnabled turns recent activity on or off; off deletes what was kept.
func (h *History) SetEnabled(ctx context.Context, u *auth.User, on bool) error {
	if !on {
		if err := h.store.DeleteAll(ctx, u.ID); err != nil {
			return err
		}
	}
	return h.store.SetEnabled(ctx, u.ID, on)
}

// Remove deletes one game from the owner's recent activity ("" deletes them all).
func (h *History) Remove(ctx context.Context, u *auth.User, name string) error {
	if name == "" {
		return h.store.DeleteAll(ctx, u.ID)
	}
	return h.store.Delete(ctx, u.ID, name)
}

// PurgeUser deletes an account's recent activity and its switch (account deletion; the
// partition list in instance/account_delete_repo.go does the same for the pipeline).
func (h *History) PurgeUser(ctx context.Context, userID int64) error {
	if err := h.store.DeleteAll(ctx, userID); err != nil {
		return err
	}
	return h.store.SetEnabled(ctx, userID, false)
}

func contains(ids []int64, v int64) bool {
	for _, x := range ids {
		if x == v {
			return true
		}
	}
	return false
}

// Sees reports whether viewer may see owner's recent activity: the owner, or a person (not
// a bot) who is their friend or shares a space with them - those who see their live
// activity - and never across a block either way.
func Sees(owner, viewer *auth.User) bool {
	if owner == nil || viewer == nil {
		return false
	}
	if viewer.ID == owner.ID {
		return true
	}
	if viewer.Bot || viewer.IsDeleted() || contains(owner.Blocks, viewer.ID) || contains(viewer.Blocks, owner.ID) {
		return false
	}
	if contains(owner.Relationships, viewer.ID) {
		return true
	}
	for _, s := range owner.Spaces {
		if contains(viewer.Spaces, s) {
			return true
		}
	}
	return false
}

// For is targetID's recent activity as viewer sees it: empty when they may not, or the owner
// keeps none. A remote account's is asked of its home instance (kept five minutes).
func (h *History) For(ctx context.Context, viewer *auth.User, targetID int64) ([]Entry, error) {
	target, err := h.users.GetByID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.IsDeleted() || target.Bot || target.System || viewer == nil || viewer.Bot {
		return []Entry{}, nil
	}
	if target.IsRemote() {
		list, err := h.remote(ctx, viewer, target)
		if err != nil {
			return nil, err
		}
		return h.enrich(ctx, list), nil
	}
	// The caller's own row fresh: the session's copy can be older than a friendship.
	if fresh, err := h.users.GetByID(ctx, viewer.ID); err == nil && fresh != nil {
		viewer = fresh
	}
	list, err := h.localFor(ctx, target, viewer)
	if err != nil {
		return nil, err
	}
	return h.enrich(ctx, list), nil
}

func (h *History) localFor(ctx context.Context, target, viewer *auth.User) ([]Played, error) {
	if auth.Suspended(ctx, viewer) || !Sees(target, viewer) {
		return []Played{}, nil
	}
	on, err := h.store.Enabled(ctx, target.ID)
	if err != nil {
		return nil, err
	}
	if !on {
		return []Played{}, nil
	}
	list, err := h.store.List(ctx, target.ID)
	if err != nil {
		return nil, err
	}
	return h.recent(list), nil
}

// FederatedPath is the signed route (under the federation base path) a viewer's instance
// asks a home instance for one of its accounts' recent activity.
const FederatedPath = "/users/recent-activity"

// FederatedRequest is POST /federation/v1/users/recent-activity: whose, and who is asking.
type FederatedRequest struct {
	User   string `json:"user"`
	Viewer string `json:"viewer"`
}

// FederatedReply is its answer: names and times only. Each instance adds game details of
// its own, served through its own image proxy.
type FederatedReply struct {
	Games []Played `json:"games"`
}

func (h *History) remote(ctx context.Context, viewer, target *auth.User) ([]Played, error) {
	if h.fed == nil {
		return []Played{}, nil
	}
	key := h.prefix + "recent:remote:" + id.Format(target.ID) + ":" + id.Format(viewer.ID)
	if h.rdb != nil {
		if raw, err := h.rdb.Get(ctx, key).Bytes(); err == nil {
			var cachedList []Played
			if json.Unmarshal(raw, &cachedList) == nil {
				return cachedList, nil
			}
		}
	}
	var reply FederatedReply
	req := FederatedRequest{User: h.fed.FIDOf(target), Viewer: h.fed.FIDOf(viewer)}
	if err := h.fed.Ask(ctx, target.HomeDomain, "POST", FederatedPath, req, &reply); err != nil {
		// An older home has no such route, an unreachable one answers nothing: no activity.
		return []Played{}, nil
	}
	now := h.now()
	in := make([]Played, 0, len(reply.Games))
	for _, p := range reply.Games {
		name, ok := auth.SanitizeActivityName(p.Name)
		if !ok || p.LastPlayedAt > now.Add(time.Minute).UnixMilli() {
			continue
		}
		p.Name = name
		if p.StartedAt <= 0 || p.StartedAt > p.LastPlayedAt {
			p.StartedAt = p.LastPlayedAt
		}
		in = append(in, p)
		if len(in) >= MaxRecentGames {
			break
		}
	}
	out := h.recent(in)
	if h.rdb != nil {
		if raw, err := json.Marshal(out); err == nil {
			h.rdb.Set(ctx, key, raw, remoteCacheTTL)
		}
	}
	return out, nil
}

// ForPeer answers a peer's question about one of this instance's accounts, for one of the
// peer's own users. Without a viewer the answer is empty: recent activity has no public
// audience.
func (h *History) ForPeer(ctx context.Context, requester string, req FederatedRequest) (*FederatedReply, error) {
	empty := &FederatedReply{Games: []Played{}}
	if h.fed == nil || req.User == "" || req.Viewer == "" {
		return empty, nil
	}
	targetID, domain, err := h.fed.ResolveFID(ctx, req.User)
	if err != nil || domain != h.fed.LocalDomain() {
		return empty, nil
	}
	viewerID, vdomain, err := h.fed.ResolveFID(ctx, req.Viewer)
	// A peer asks for its own users only, and only ones this instance knows.
	if err != nil || vdomain != requester || requester == "" {
		return empty, nil
	}
	target, err := h.users.GetByID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	viewer, err := h.users.GetByID(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.IsRemote() || target.IsDeleted() || target.Bot || target.System || viewer == nil {
		return empty, nil
	}
	list, err := h.localFor(ctx, target, viewer)
	if err != nil {
		return nil, err
	}
	return &FederatedReply{Games: list}, nil
}
