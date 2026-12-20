package stargate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// The activity store: what each user is doing right now ("Playing X"), in Redis only.
//
//   - <prefix>presence:activity:<user_id> is a HASH with one field per gateway connection
//     and activity type it reported (the Client's connID, never the session id: every bot
//     connection has session 0 and browser tabs share one; a game's field is the bare id, a
//     song's the id followed by "l" - see connField). Written only by the gateway,
//     EXPIREd 12 h after every write as a crash net. Each entry is also listed under the
//     gateway node that wrote it (nodes.go), so a dead node's entries are cleared when it is
//     reaped; the whole set is emptied through the index below only when the gateway tier
//     starts from nothing.
//   - <prefix>presence:activity:users is the index of user ids with such a hash.
//   - <prefix>presence:activity:fed:<user_id> is a STRING: the game a remote user's home
//     instance relayed, and <prefix>presence:activity:fedl:<user_id> the song (POST /federation/v1/users/presence), written by the API process,
//     SET with a 12 h expiry and deleted on a clear. It is not in the index, so a gateway
//     restart does not wipe remote users' activities.
//
// Each value is JSON {"at", "type", "name", "started_at", ...} with "at" (the server's
// receive time, unix ms) first. A user has an effective activity per type - the one every
// surface shows: of that type's entries, the one with the greatest "at" (ties: the greater
// field name, the federated entry being field "fed"). Writes go through one Lua script that also reads the effective activity
// before and after, so two connections writing at once cannot both miss a change.

const (
	// activityTTL is how long an entry outlives its last write if nothing removes it.
	activityTTL = 12 * time.Hour
	// activityFedField is the federated entry's name in the effective-activity tie-break.
	activityFedField = "fed"
)

// ActivityStore keeps the activities connections and peers report. Every method is safe
// for concurrent use; changed reports whether any of the user's effective activities differs
// after the write.
type ActivityStore interface {
	// SetConn stores the activity one gateway connection reports, in that type's entry.
	SetConn(ctx context.Context, userID, connID int64, a auth.Activity, at int64) (changed bool, err error)
	// ClearConn removes a connection's entry of one type (op 9 dropping it), or with typ ""
	// both (the socket gone for good).
	ClearConn(ctx context.Context, userID, connID int64, typ string) (changed bool, err error)
	// SetFederated stores (a != nil) or clears (a == nil) a remote user's relayed activity
	// of one type.
	SetFederated(ctx context.Context, userID int64, typ string, a *auth.Activity, at int64) (changed bool, err error)
	// Effective reads the effective activities of many users in one round trip, the game
	// before the song. Users with none are absent from the map.
	Effective(ctx context.Context, userIDs []int64) (map[int64][]auth.Activity, error)
}

// activityTypes are the types the store keeps, in the order Effective lists them.
var activityTypes = []string{auth.ActivityTypePlaying, auth.ActivityTypeListening}

// connField is a connection's field for an activity type.
func connField(connID int64, typ string) string {
	if typ == auth.ActivityTypeListening {
		return id.Format(connID) + "l"
	}
	return id.Format(connID)
}

// fieldType is the type a connection field holds (connField's inverse).
func fieldType(field string) string {
	if strings.HasSuffix(field, "l") {
		return auth.ActivityTypeListening
	}
	return auth.ActivityTypePlaying
}

// storedActivity is one entry's value. Field order matters: the Lua script finds "at" by
// the value's prefix.
type storedActivity struct {
	At        int64  `json:"at"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	StartedAt int64  `json:"started_at"`
	EndsAt    int64  `json:"ends_at,omitempty"`
	Artist    string `json:"artist,omitempty"`
	Album     string `json:"album,omitempty"`
	Player    string `json:"player,omitempty"`
	Art       string `json:"art,omitempty"`
}

func (v storedActivity) activity() auth.Activity {
	return auth.Activity{Type: v.Type, Name: v.Name, StartedAt: v.StartedAt, EndsAt: v.EndsAt,
		Artist: v.Artist, Album: v.Album, Player: v.Player, Art: v.Art}
}

func encodeActivity(a auth.Activity, at int64) string {
	raw, _ := json.Marshal(storedActivity{At: at, Type: a.Type, Name: a.Name, StartedAt: a.StartedAt, EndsAt: a.EndsAt,
		Artist: a.Artist, Album: a.Album, Player: a.Player, Art: a.Art})
	return string(raw)
}

func decodeActivity(raw string) (storedActivity, bool) {
	var v storedActivity
	if raw == "" || json.Unmarshal([]byte(raw), &v) != nil || v.At < 0 || v.Type == "" {
		return storedActivity{}, false
	}
	return v, true
}

// pickEffective is the effective-activity rule for one type, shared by the batch read and
// the memory store; the Lua script implements the same one. fed is that type's federated
// entry. A value whose own type is not typ is ignored.
func pickEffective(fields map[string]string, fed, typ string) *auth.Activity {
	var best *storedActivity
	bestField := ""
	consider := func(field, raw string) {
		v, ok := decodeActivity(raw)
		if !ok || v.Type != typ {
			return
		}
		if best == nil || v.At > best.At || (v.At == best.At && field > bestField) {
			best, bestField = &v, field
		}
	}
	for f, raw := range fields {
		if fieldType(f) == typ {
			consider(f, raw)
		}
	}
	consider(activityFedField, fed)
	if best == nil {
		return nil
	}
	a := best.activity()
	return &a
}

// effectiveAll is every type's effective activity, the game first; feds holds each type's
// federated entry.
func effectiveAll(fields map[string]string, feds map[string]string) []auth.Activity {
	var out []auth.Activity
	for _, typ := range activityTypes {
		if a := pickEffective(fields, feds[typ], typ); a != nil {
			out = append(out, *a)
		}
	}
	return out
}

// sameActivities compares two effectiveAll results.
func sameActivities(a, b []auth.Activity) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !auth.SameActivity(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

// ---- Redis -----------------------------------------------------------------------------

// RedisActivityStore is the ActivityStore both binaries use.
type RedisActivityStore struct {
	rdb    *redis.Client
	prefix string
	// nodeOf names the gateway node whose connections write here (nodes.go), so a dead
	// node's entries can be found and cleared; nil in the API, which writes none.
	nodeOf func() string
}

// NewActivityStore keys the store with the deployment's REDIS_CACHE_PREFIX, so two
// instances sharing one Redis database do not see each other's activities.
func NewActivityStore(rdb *redis.Client, prefix string) *RedisActivityStore {
	return &RedisActivityStore{rdb: rdb, prefix: prefix}
}

var errNoActivityRedis = errors.New("activity store has no redis client")

func (s *RedisActivityStore) connKey(userID int64) string {
	return s.prefix + "presence:activity:" + id.Format(userID)
}

func (s *RedisActivityStore) fedKey(userID int64) string {
	return s.prefix + "presence:activity:fed:" + id.Format(userID)
}

func (s *RedisActivityStore) fedListenKey(userID int64) string {
	return s.prefix + "presence:activity:fedl:" + id.Format(userID)
}

func (s *RedisActivityStore) indexKey() string {
	return s.prefix + "presence:activity:users"
}

// nodeActsKey is the SET of "user:conn" entries a node's connections wrote.
func (s *RedisActivityStore) nodeActsKey(node string) string {
	return s.prefix + "presence:node:" + node + ":acts"
}

// activityWriteScript applies one write and returns each type's effective entry (its raw
// value, "" for none) before and after it: game before, song before, game after, song after.
//
// KEYS: 1 the user's connection hash, 2 the user's federated game, 3 the index set,
// 4 the writing node's entry set (nodes.go; untouched when ARGV 6 is empty), 5 the user's
// federated song.
// ARGV: 1 op (hset | hdel | fset | fdel), 2 field (fset/fdel: "p" game, "l" song), 3 value,
// 4 ttl seconds, 5 user id, 6 the node entry ("user:field") or "".
var activityWriteScript = redis.NewScript(activityWriteLua)

const activityWriteLua = `
local function at_of(v)
  if type(v) ~= 'string' then return nil end
  local n = string.match(v, '^{"at":(%d+),')
  if n then return tonumber(n) end
  return nil
end
-- listen: whether a connection field holds a song (its id ends in "l").
local function effective(listen, fedkey)
  local best, best_at, best_field = false, -1, ''
  local h = redis.call('HGETALL', KEYS[1])
  for i = 1, #h, 2 do
    if (string.sub(h[i], -1) == 'l') == listen then
      local a = at_of(h[i + 1])
      if a and (a > best_at or (a == best_at and h[i] > best_field)) then
        best, best_at, best_field = h[i + 1], a, h[i]
      end
    end
  end
  local f = redis.call('GET', fedkey)
  local a = at_of(f)
  if a and (a > best_at or (a == best_at and 'fed' > best_field)) then
    best = f
  end
  return best
end
local before_p = effective(false, KEYS[2])
local before_l = effective(true, KEYS[5])
local op = ARGV[1]
if op == 'hset' then
  redis.call('HSET', KEYS[1], ARGV[2], ARGV[3])
  redis.call('EXPIRE', KEYS[1], ARGV[4])
  redis.call('SADD', KEYS[3], ARGV[5])
  if ARGV[6] ~= '' then redis.call('SADD', KEYS[4], ARGV[6]) end
elseif op == 'hdel' then
  redis.call('HDEL', KEYS[1], ARGV[2])
  if ARGV[6] ~= '' then redis.call('SREM', KEYS[4], ARGV[6]) end
  if redis.call('EXISTS', KEYS[1]) == 0 then
    redis.call('SREM', KEYS[3], ARGV[5])
  end
elseif op == 'fset' or op == 'fdel' then
  local fk = KEYS[2]
  if ARGV[2] == 'l' then fk = KEYS[5] end
  if op == 'fset' then
    redis.call('SET', fk, ARGV[3], 'EX', ARGV[4])
  else
    redis.call('DEL', fk)
  end
end
return {before_p or '', before_l or '', effective(false, KEYS[2]) or '', effective(true, KEYS[5]) or ''}
`

func (s *RedisActivityStore) write(ctx context.Context, userID int64, op, field, value string) (bool, error) {
	if s == nil || s.rdb == nil {
		return false, errNoActivityRedis
	}
	node, entry := "", ""
	if s.nodeOf != nil && (op == "hset" || op == "hdel") {
		node, entry = s.nodeOf(), id.Format(userID)+":"+field
	}
	return s.writeAt(ctx, userID, op, field, value, node, entry)
}

// writeRaw is write without recording the entry under any node.
func (s *RedisActivityStore) writeRaw(ctx context.Context, userID int64, op, field, value string) (bool, error) {
	return s.writeAt(ctx, userID, op, field, value, "", "")
}

func (s *RedisActivityStore) writeAt(ctx context.Context, userID int64, op, field, value, node, entry string) (bool, error) {
	keys := []string{s.connKey(userID), s.fedKey(userID), s.indexKey(), s.nodeActsKey(node), s.fedListenKey(userID)}
	res, err := activityWriteScript.Run(ctx, s.rdb, keys, op, field, value, int64(activityTTL/time.Second), id.Format(userID), entry).StringSlice()
	if err != nil {
		return false, err
	}
	if len(res) != 4 {
		return false, errors.New("activity script: unexpected reply")
	}
	return !auth.SameActivity(effectiveOf(res[0]), effectiveOf(res[2])) || !auth.SameActivity(effectiveOf(res[1]), effectiveOf(res[3])), nil
}

func effectiveOf(raw string) *auth.Activity {
	v, ok := decodeActivity(raw)
	if !ok {
		return nil
	}
	a := v.activity()
	return &a
}

func (s *RedisActivityStore) SetConn(ctx context.Context, userID, connID int64, a auth.Activity, at int64) (bool, error) {
	return s.write(ctx, userID, "hset", connField(connID, a.Type), encodeActivity(a, at))
}

func (s *RedisActivityStore) ClearConn(ctx context.Context, userID, connID int64, typ string) (bool, error) {
	if typ != "" {
		return s.write(ctx, userID, "hdel", connField(connID, typ), "")
	}
	changed := false
	for _, t := range activityTypes {
		c, err := s.write(ctx, userID, "hdel", connField(connID, t), "")
		if err != nil {
			return changed, err
		}
		changed = changed || c
	}
	return changed, nil
}

func (s *RedisActivityStore) SetFederated(ctx context.Context, userID int64, typ string, a *auth.Activity, at int64) (bool, error) {
	which := "p"
	if typ == auth.ActivityTypeListening {
		which = "l"
	}
	if a == nil {
		return s.write(ctx, userID, "fdel", which, "")
	}
	if a.Type != typ {
		return false, auth.ErrInvalidActivity
	}
	return s.write(ctx, userID, "fset", which, encodeActivity(*a, at))
}

func (s *RedisActivityStore) Effective(ctx context.Context, userIDs []int64) (map[int64][]auth.Activity, error) {
	out := map[int64][]auth.Activity{}
	if len(userIDs) == 0 {
		return out, nil
	}
	if s == nil || s.rdb == nil {
		return out, errNoActivityRedis
	}
	type reads struct {
		conns    *redis.MapStringStringCmd
		fed, fdl *redis.StringCmd
	}
	seen := make(map[int64]struct{}, len(userIDs))
	ids := make([]int64, 0, len(userIDs))
	for _, uid := range userIDs {
		if _, dup := seen[uid]; !dup {
			seen[uid] = struct{}{}
			ids = append(ids, uid)
		}
	}
	cmds := make([]reads, len(ids))
	_, err := s.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, uid := range ids {
			cmds[i] = reads{conns: p.HGetAll(ctx, s.connKey(uid)), fed: p.Get(ctx, s.fedKey(uid)), fdl: p.Get(ctx, s.fedListenKey(uid))}
		}
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		return out, err
	}
	for i, uid := range ids {
		fields, _ := cmds[i].conns.Result()
		fed, _ := cmds[i].fed.Result()
		fdl, _ := cmds[i].fdl.Result()
		if acts := effectiveAll(fields, map[string]string{auth.ActivityTypePlaying: fed, auth.ActivityTypeListening: fdl}); len(acts) > 0 {
			out[uid] = acts
		}
	}
	return out, nil
}

// PurgeConnections empties every connection hash, for a gateway tier starting from nothing:
// no other node is registered (nodes.go), so no live socket wrote any of them. Federated
// entries are left alone: the API owns them.
func (s *RedisActivityStore) PurgeConnections(ctx context.Context) error {
	if s == nil || s.rdb == nil {
		return errNoActivityRedis
	}
	members, err := s.rdb.SMembers(ctx, s.indexKey()).Result()
	if err != nil {
		return err
	}
	for start := 0; start < len(members); start += 500 {
		end := min(start+500, len(members))
		keys := make([]string, 0, end-start)
		for _, m := range members[start:end] {
			if uid, err := id.Parse(m); err == nil {
				keys = append(keys, s.connKey(uid))
			}
		}
		if len(keys) > 0 {
			if err := s.rdb.Del(ctx, keys...).Err(); err != nil {
				return err
			}
		}
	}
	return s.rdb.Del(ctx, s.indexKey()).Err()
}

// drainNode clears every entry a dead node's connections left, returning the users whose
// effective activity changed.
func (s *RedisActivityStore) drainNode(ctx context.Context, node string) ([]int64, error) {
	if s == nil || s.rdb == nil {
		return nil, errNoActivityRedis
	}
	var changed []int64
	seen := map[int64]struct{}{}
	key := s.nodeActsKey(node)
	for {
		members, err := s.rdb.SPopN(ctx, key, nodeBatch).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return changed, err
		}
		if len(members) == 0 {
			return changed, nil
		}
		for _, m := range members {
			u, c, ok := strings.Cut(m, ":")
			if !ok {
				continue
			}
			uid, err1 := id.Parse(u)
			if err1 != nil {
				continue
			}
			// The field is the connection id as written; a plain hdel, the node's entry
			// being what SPOP already took.
			ch, err := s.writeRaw(ctx, uid, "hdel", c, "")
			if err != nil {
				return changed, err
			}
			if _, dup := seen[uid]; ch && !dup {
				seen[uid] = struct{}{}
				changed = append(changed, uid)
			}
		}
	}
}

// ---- in memory ---------------------------------------------------------------------------

// MemoryActivityStore is an ActivityStore in process memory with the Redis store's rules,
// for tests (in this package and the modules that attach activities to lists) and for a
// process that runs without Redis. It counts Effective calls, so a test can check that a
// list costs one read.
type MemoryActivityStore struct {
	mu    sync.Mutex
	conns map[int64]map[string]string
	// fed is each user's federated entries by type.
	fed   map[int64]map[string]string
	reads int
}

func NewMemoryActivityStore() *MemoryActivityStore {
	return &MemoryActivityStore{conns: map[int64]map[string]string{}, fed: map[int64]map[string]string{}}
}

func (m *MemoryActivityStore) effectiveLocked(userID int64) []auth.Activity {
	return effectiveAll(m.conns[userID], m.fed[userID])
}

func (m *MemoryActivityStore) apply(userID int64, write func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	before := m.effectiveLocked(userID)
	write()
	return !sameActivities(before, m.effectiveLocked(userID))
}

func (m *MemoryActivityStore) SetConn(_ context.Context, userID, connID int64, a auth.Activity, at int64) (bool, error) {
	return m.apply(userID, func() {
		if m.conns[userID] == nil {
			m.conns[userID] = map[string]string{}
		}
		m.conns[userID][connField(connID, a.Type)] = encodeActivity(a, at)
	}), nil
}

func (m *MemoryActivityStore) ClearConn(_ context.Context, userID, connID int64, typ string) (bool, error) {
	return m.apply(userID, func() {
		for _, t := range activityTypes {
			if typ == "" || typ == t {
				delete(m.conns[userID], connField(connID, t))
			}
		}
		if len(m.conns[userID]) == 0 {
			delete(m.conns, userID)
		}
	}), nil
}

func (m *MemoryActivityStore) SetFederated(_ context.Context, userID int64, typ string, a *auth.Activity, at int64) (bool, error) {
	if a != nil && a.Type != typ {
		return false, auth.ErrInvalidActivity
	}
	return m.apply(userID, func() {
		if a == nil {
			delete(m.fed[userID], typ)
			if len(m.fed[userID]) == 0 {
				delete(m.fed, userID)
			}
			return
		}
		if m.fed[userID] == nil {
			m.fed[userID] = map[string]string{}
		}
		m.fed[userID][typ] = encodeActivity(*a, at)
	}), nil
}

func (m *MemoryActivityStore) Effective(_ context.Context, userIDs []int64) (map[int64][]auth.Activity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	out := map[int64][]auth.Activity{}
	for _, uid := range userIDs {
		if acts := m.effectiveLocked(uid); len(acts) > 0 {
			out[uid] = acts
		}
	}
	return out, nil
}

// Reads is how many times Effective was called.
func (m *MemoryActivityStore) Reads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

// Conns is how many connection entries the store holds for a user.
func (m *MemoryActivityStore) Conns(userID int64) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.conns[userID])
}

// HasFederated reports whether a federated entry of any type is stored for the user.
func (m *MemoryActivityStore) HasFederated(userID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.fed[userID]) > 0
}

// ---- the process-wide store ----------------------------------------------------------------

var (
	activityMu    sync.RWMutex
	activityStore ActivityStore
)

// SetActivityStore installs the store both binaries read and write through: the gateway
// (op 9, disconnects, READY, PRESENCE_UPDATE) and the API (lists, PATCH status, federation).
// Both must use the same Redis and prefix, or a status change in one would publish without
// the activity the other wrote. nil turns activities off.
func SetActivityStore(s ActivityStore) {
	activityMu.Lock()
	activityStore = s
	activityMu.Unlock()
}

// CurrentActivityStore is the installed store, nil when there is none.
func CurrentActivityStore() ActivityStore {
	activityMu.RLock()
	defer activityMu.RUnlock()
	return activityStore
}

// ActivitiesFor reads many users' effective activities in one round trip. A missing store
// or a Redis failure reads as "nobody is doing anything": an activity is never worth
// failing a list for.
func ActivitiesFor(ctx context.Context, userIDs []int64) map[int64][]auth.Activity {
	st := CurrentActivityStore()
	if st == nil || len(userIDs) == 0 {
		return nil
	}
	out, err := st.Effective(ctx, userIDs)
	if err != nil {
		logger.Warn("stargate", "activity read failed: %v", err)
		return nil
	}
	return out
}

// ActivitiesOf is ActivitiesFor for one user.
func ActivitiesOf(ctx context.Context, userID int64) []auth.Activity {
	return ActivitiesFor(ctx, []int64{userID})[userID]
}

// visibleToOthers reports whether others see the user as anything but offline, the only
// case in which an activity is shown to them.
func visibleToOthers(u *auth.User) bool {
	return u != nil && auth.ToPublicPresence(u.Presence, true).Status != "offline"
}

// VisibleActivities reads, in one round trip, the activities of the users in a list that
// others would see them with - those who do not look offline; everyone else is skipped
// without a read, since WithActivities would drop theirs anyway.
func VisibleActivities(ctx context.Context, users []*auth.User) map[int64][]auth.Activity {
	ids := make([]int64, 0, len(users))
	for _, u := range users {
		if visibleToOthers(u) {
			ids = append(ids, u.ID)
		}
	}
	return ActivitiesFor(ctx, ids)
}

// VisibleActivitiesOf is VisibleActivities for one user (a single member or friend payload).
func VisibleActivitiesOf(ctx context.Context, u *auth.User) []auth.Activity {
	if !visibleToOthers(u) {
		return nil
	}
	return ActivitiesOf(ctx, u.ID)
}
