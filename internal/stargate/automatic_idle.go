package stargate

import (
	"context"
	"sync"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/redis/go-redis/v9"
)

// Idle entries belong to a socket, not a login session. A browser tab shares its session
// with other tabs. Node liveness and connection counts remain the registry's authority:
// an unreported/older connection is active, and a crashed node never keeps someone idle.
// Socket entries are removed on cleanup. Keys expire after 12 hours, refreshed by pongs;
// the last aggregate is kept through the existing disconnect grace period.
// No input, timestamps of input, or activity history is sent or retained.
type AutomaticIdleStore struct {
	rdb    *redis.Client
	prefix string
}

func NewAutomaticIdleStore(rdb *redis.Client, prefix string) *AutomaticIdleStore {
	return &AutomaticIdleStore{rdb: rdb, prefix: prefix}
}
func (s *AutomaticIdleStore) keys(userID int64) []string {
	return []string{s.prefix + "presence:idle:" + id.Format(userID), s.prefix + "presence:idle:last:" + id.Format(userID), s.prefix + "presence:nodes"}
}

const automaticIdleRule = `
local counts = {}
for _, node in ipairs(redis.call('HVALS', KEYS[1])) do counts[node] = (counts[node] or 0) + 1 end
local total, idle = 0, 0
for _, node in ipairs(redis.call('SMEMBERS', KEYS[3])) do
 local base = ARGV[2] .. node
 if redis.call('EXISTS', base .. ':alive') == 1 then
  local n = tonumber(redis.call('HGET', base .. ':conns', ARGV[1]) or '0')
  total = total + n
  idle = idle + math.min(n, counts[node] or 0)
 end
end
local previous = tonumber(redis.call('GET', KEYS[2]) or '0')
local current = previous
if total > 0 then current = 0; if idle >= total then current = 1 end end
`

var automaticIdleWrite = redis.NewScript(`
if ARGV[3] == 'idle' then redis.call('HSET', KEYS[1], ARGV[4], ARGV[5])
elseif ARGV[3] == 'active' or ARGV[3] == 'closed' then redis.call('HDEL', KEYS[1], ARGV[4]) end
redis.call('EXPIRE', KEYS[1], 43200)
` + automaticIdleRule + `
redis.call('SET', KEYS[2], current, 'EX', 43200)
if ARGV[3] == 'closed' and total == 0 then
 redis.call('DEL', KEYS[1])
end
if current ~= previous then return 1 else return 0 end
`)

func (s *AutomaticIdleStore) update(ctx context.Context, userID, connID int64, node, state string) (bool, error) {
	if s == nil || s.rdb == nil {
		return false, nil
	}
	v, err := automaticIdleWrite.Run(ctx, s.rdb, s.keys(userID), id.Format(userID), s.prefix+"presence:node:", state, id.Format(connID), node).Int()
	return v == 1, err
}
func (s *AutomaticIdleStore) Read(ctx context.Context, ids []int64) (map[int64]bool, error) {
	out := make(map[int64]bool, len(ids))
	if s == nil || s.rdb == nil {
		return out, nil
	}
	// Use EVAL rather than EVALSHA inside a pipeline: a fresh process must work before the
	// script cache is warm, without an unhandled NOSCRIPT result on its first member list.
	pipe := s.rdb.Pipeline()
	cmds := make(map[int64]*redis.Cmd, len(ids))
	for _, uid := range ids {
		if _, ok := cmds[uid]; !ok {
			cmds[uid] = pipe.Eval(ctx, automaticIdleRule+`return current`, s.keys(uid), id.Format(uid), s.prefix+"presence:node:")
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	for uid, cmd := range cmds {
		v, err := cmd.Int()
		if err != nil {
			return nil, err
		}
		out[uid] = v == 1
	}
	return out, nil
}

// Only the gateway writes; the API reads the same overlay for profile/member snapshots.
func (p *DefaultPresenceNotifier) AutomaticIdleChanged(ctx context.Context, userID int64) {
	if p.userRepo == nil {
		return
	}
	u, err := p.userRepo.GetByID(ctx, userID)
	if err != nil || u == nil || !u.Presence.Online {
		return
	}
	if u.Presence.Status != "online" && u.Presence.Status != "" && u.Presence.Status != "offline" {
		return
	}
	// A report on another node can land between our read and publication. Settle after
	// publishing as connect/disconnect does, so an older idle event cannot remain last.
	for attempt := 0; attempt < 3; attempt++ {
		before := auth.CurrentPublicPresence(ctx, u, false)
		PublishPresenceUpdate(ctx, p.redis, p.region, u)
		if p.federator != nil {
			p.federator.AfterPresenceChanged(ctx, u)
		}
		current, err := p.userRepo.GetByID(ctx, userID)
		if err != nil || current == nil {
			return
		}
		after := auth.CurrentPublicPresence(ctx, current, false)
		if before.Status == after.Status && before.CustomStatus == after.CustomStatus {
			return
		}
		u = current
	}

}

// A synchronous, infrequent write on the read loop, serialized with disconnect cleanup.
// Repeated reports are cheap locally; a bucket bounds malicious alternating reports.
type clientAutomaticIdle struct {
	sync.Mutex
	idle, closed bool
	synced       time.Time
	tokens       float64
	refilled     time.Time
}

func (c *Client) handleAutomaticIdle(d interface{}) {
	payload, ok := d.(map[string]interface{})
	if !ok {
		c.sendError(4000, "invalid idle report")
		return
	}
	idle, ok := payload["idle"].(bool)
	if !ok {
		c.sendError(4000, "idle must be a boolean")
		return
	}
	c.idle.Lock()
	defer c.idle.Unlock()
	now := time.Now()
	if c.idle.closed || (c.idle.idle == idle && now.Sub(c.idle.synced) < 30*time.Second) {
		return
	}
	if c.idle.refilled.IsZero() {
		c.idle.tokens = 5
	} else {
		c.idle.tokens = min(5, c.idle.tokens+now.Sub(c.idle.refilled).Seconds())
	}
	c.idle.refilled = now
	if c.idle.tokens < 1 {
		c.sendError(4029, "idle reports too frequent")
		return
	}
	c.idle.tokens--
	c.idle.idle = idle
	c.syncAutomaticIdleLocked("report")
}
func (c *Client) refreshAutomaticIdle() {
	c.idle.Lock()
	defer c.idle.Unlock()
	if !c.idle.closed {
		c.syncAutomaticIdleLocked("report")
	}
}
func (c *Client) closeAutomaticIdle() {
	c.idle.Lock()
	defer c.idle.Unlock()
	c.idle.closed = true
	c.syncAutomaticIdleLocked("closed")
}
func (c *Client) syncAutomaticIdleLocked(mode string) {
	if c.hub.idle == nil || c.hub.nodes == nil {
		return
	}
	state := "active"
	if c.idle.idle {
		state = "idle"
	}
	if mode == "closed" {
		state = "closed"
	}
	ctx, cancel := context.WithTimeout(context.Background(), authzTimeout)
	defer cancel()
	changed, err := c.hub.idle.update(ctx, c.userID, c.connID, c.hub.nodes.Node(), state)
	if err != nil {
		return
	} // The next pong retries, including a failed report after input.
	c.idle.synced = time.Now()
	if changed {
		c.hub.notifyAutomaticIdle(ctx, c.userID)
	}
}
func (h *Hub) notifyAutomaticIdle(ctx context.Context, userID int64) {
	if notifier, ok := h.presenceNotify.(interface{ AutomaticIdleChanged(context.Context, int64) }); ok {
		notifier.AutomaticIdleChanged(ctx, userID)
	}
}
func (h *Hub) RefreshUserAutomaticIdle(ctx context.Context, userID int64) {
	changed, err := h.idle.update(ctx, userID, 0, "", "refresh")
	if err == nil && changed {
		h.notifyAutomaticIdle(ctx, userID)
	}
}
