package stargate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// The node registry: what lets several gateway processes share one instance.
//
// Each gateway process is a node with an id of its own, fresh at every start (hostname plus
// a random suffix), so two replicas never share one and a restarted process never inherits
// its predecessor's state - which is reaped like any dead node's. Per node, in Redis:
//
//   - <prefix>presence:node:<node>:alive is the heartbeat: a token, renewed every
//     nodeHeartbeat with a nodeTTL expiry. A node whose key lapsed is dead.
//   - <prefix>presence:node:<node>:users is the SET of users present on the node: from their
//     first socket there until the grace period after their last one ends.
//   - <prefix>presence:node:<node>:conns is a HASH user id -> live sockets on the node, which
//     the per-account connection cap sums across live nodes.
//   - <prefix>presence:node:<node>:acts is the SET of "user:conn" activity entries the node's
//     connections wrote (activity_store.go), so a dead node's entries can be cleared.
//
// <prefix>presence:nodes lists the nodes not yet reaped, <prefix>presence:nodes:dead the
// ones being drained. OnlinePresenceKey - users present on at least one node - is kept
// alongside, in the same Lua scripts, so "first node" and "last node" are decided
// atomically: a user goes online when the first node takes them and offline when the last
// one lets them go, whichever gateways their sockets are on.
//
// The scripts read keys they are not handed (each node's sets), which a standalone or a
// replicated Redis allows and Redis Cluster does not; the gateway's Redis is standalone.
const (
	nodeHeartbeat = 10 * time.Second
	nodeTTL       = 30 * time.Second
	// nodeReapEvery is how often every node looks for dead ones.
	nodeReapEvery = 10 * time.Second
	// nodePruneEvery is how often the online set is checked for users no node holds - left
	// by a reaper that died mid-drain, or by a gateway from before the registry.
	nodePruneEvery = 10 * time.Minute
	// nodeBatch is how many members one script call handles, so none blocks Redis long.
	nodeBatch = 500
)

// NodeHooks is what the registry calls back into. Every hook is optional.
type NodeHooks struct {
	// ConnectionsChanged recomputes automatic idle after a dead node loses its sockets.
	ConnectionsChanged func(context.Context, int64)
	// Local lists the users present on this node: user id -> live sockets (0 while one is
	// in its grace period). Used to re-register after this node was reaped while alive.
	Local func() map[int64]int
	// WentOffline is a user no node holds any more, after a node holding them died.
	WentOffline func(ctx context.Context, userID int64)
	// CameBack is a user this node re-registered whom the online set had dropped.
	CameBack func(ctx context.Context, userID int64)
	// ActivityGone is a user whose effective activity changed because a dead node's
	// connections' entries were cleared.
	ActivityGone func(ctx context.Context, userID int64)
}

// NodeRegistry is one gateway process's place in the registry.
type NodeRegistry struct {
	rdb       *redis.Client
	prefix    string
	onlineKey string
	acts      *RedisActivityStore // optional; drains dead nodes' activity entries

	mu    sync.RWMutex
	node  string
	token string
}

// NewNodeRegistry names a fresh node. prefix is REDIS_CACHE_PREFIX; acts, when set, is the
// gateway's activity store, which from now on records its entries under this node.
func NewNodeRegistry(rdb *redis.Client, prefix string, acts *RedisActivityStore) *NodeRegistry {
	r := &NodeRegistry{rdb: rdb, prefix: prefix, onlineKey: OnlinePresenceKey, acts: acts}
	r.node, r.token = newNodeID(), randomHex(8)
	if acts != nil {
		acts.nodeOf = r.Node
	}
	return r
}

func newNodeID() string {
	host, _ := os.Hostname()
	host = strings.Map(func(r rune) rune {
		if r == ':' || r == ' ' {
			return '-'
		}
		return r
	}, host)
	if host == "" {
		host = "gateway"
	}
	return host + "-" + randomHex(4)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Node is this process's current node id.
func (r *NodeRegistry) Node() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.node
}

func (r *NodeRegistry) current() (node, token string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.node, r.token
}

func (r *NodeRegistry) nodePrefix() string     { return r.prefix + "presence:node:" }
func (r *NodeRegistry) nodesKey() string       { return r.prefix + "presence:nodes" }
func (r *NodeRegistry) deadKey() string        { return r.prefix + "presence:nodes:dead" }
func (r *NodeRegistry) key(n, k string) string { return r.nodePrefix() + n + ":" + k }

// ---- scripts ---------------------------------------------------------------------------

// KEYS: 1 alive, 2 nodes. ARGV: 1 token, 2 ttl seconds, 3 node.
// Returns 1 when the node was alive and listed already, 0 when it (re)registered.
var nodeHeartbeatScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
local added = redis.call('SADD', KEYS[2], ARGV[3])
if cur == ARGV[1] and added == 0 then return 1 end
return 0
`)

// KEYS: 1 node users, 2 online. ARGV: 1 user. Returns 1 when no node held the user.
var nodeJoinScript = redis.NewScript(`
redis.call('SADD', KEYS[1], ARGV[1])
return redis.call('SADD', KEYS[2], ARGV[1])
`)

// KEYS: 1 node users, 2 online, 3 nodes. ARGV: 1 user, 2 node key prefix.
// Returns 1 when this was the last node holding the user (now gone from the online set).
var nodeLeaveScript = redis.NewScript(`
redis.call('SREM', KEYS[1], ARGV[1])
for _, n in ipairs(redis.call('SMEMBERS', KEYS[3])) do
  if redis.call('SISMEMBER', ARGV[2] .. n .. ':users', ARGV[1]) == 1 then return 0 end
end
return redis.call('SREM', KEYS[2], ARGV[1])
`)

// KEYS: 1 nodes, 2 this node's conns. ARGV: 1 user, 2 max, 3 node key prefix.
// Counts the user's sockets on every live node; takes one more on this node when under max.
var nodeAcquireScript = redis.NewScript(`
local total = 0
for _, n in ipairs(redis.call('SMEMBERS', KEYS[1])) do
  if redis.call('EXISTS', ARGV[3] .. n .. ':alive') == 1 then
    local v = redis.call('HGET', ARGV[3] .. n .. ':conns', ARGV[1])
    if v then total = total + tonumber(v) end
  end
end
if total >= tonumber(ARGV[2]) then return 0 end
redis.call('HINCRBY', KEYS[2], ARGV[1], 1)
return 1
`)

// KEYS: 1 this node's conns. ARGV: 1 user. Never below zero.
var nodeReleaseScript = redis.NewScript(`
local v = tonumber(redis.call('HGET', KEYS[1], ARGV[1]) or '0')
if v <= 1 then redis.call('HDEL', KEYS[1], ARGV[1]) else redis.call('HINCRBY', KEYS[1], ARGV[1], -1) end
return 1
`)

// KEYS: 1 nodes, 2 dead. ARGV: 1 node, 2 node key prefix.
// Moves a node whose heartbeat lapsed to the dead set; 1 when this caller claimed it.
var nodeClaimScript = redis.NewScript(`
if redis.call('EXISTS', ARGV[2] .. ARGV[1] .. ':alive') == 1 then return 0 end
if redis.call('SMOVE', KEYS[1], KEYS[2], ARGV[1]) == 0 then return 0 end
redis.call('DEL', ARGV[2] .. ARGV[1] .. ':conns')
return 1
`)

// KEYS: 1 dead node's users, 2 online, 3 nodes, 4 dead. ARGV: 1 node, 2 node key prefix, 3 batch.
// Pops a batch of the dead node's users and drops from the online set those no listed node
// holds. Returns {done, user...}: done is 1 once the node is drained and forgotten.
var nodeDrainScript = redis.NewScript(`
local users = redis.call('SPOP', KEYS[1], tonumber(ARGV[3]))
local nodes = redis.call('SMEMBERS', KEYS[3])
local out = {'0'}
for _, u in ipairs(users) do
  local held = false
  for _, n in ipairs(nodes) do
    if redis.call('SISMEMBER', ARGV[2] .. n .. ':users', u) == 1 then held = true break end
  end
  if not held and redis.call('SREM', KEYS[2], u) == 1 then table.insert(out, u) end
end
if redis.call('SCARD', KEYS[1]) == 0 then
  redis.call('SREM', KEYS[4], ARGV[1])
  out[1] = '1'
end
return out
`)

// KEYS: 1 online, 2 nodes, 3 dead. ARGV: 1 node key prefix, 2.. users.
// Drops from the online set the given users no node (listed or draining) holds.
var nodePruneScript = redis.NewScript(`
local nodes = redis.call('SMEMBERS', KEYS[2])
for _, n in ipairs(redis.call('SMEMBERS', KEYS[3])) do table.insert(nodes, n) end
local out = {}
for i = 2, #ARGV do
  local u = ARGV[i]
  local held = false
  for _, n in ipairs(nodes) do
    if redis.call('SISMEMBER', ARGV[1] .. n .. ':users', u) == 1 then held = true break end
  end
  if not held and redis.call('SREM', KEYS[1], u) == 1 then table.insert(out, u) end
end
return out
`)

// ---- membership ------------------------------------------------------------------------

// Join records the user present on this node; first is whether no node held them before.
func (r *NodeRegistry) Join(ctx context.Context, userID int64) (first bool, err error) {
	node, _ := r.current()
	n, err := nodeJoinScript.Run(ctx, r.rdb, []string{r.key(node, "users"), r.onlineKey}, id.Format(userID)).Int()
	return n == 1, err
}

// Leave records the user gone from this node; last is whether no other node holds them.
func (r *NodeRegistry) Leave(ctx context.Context, userID int64) (last bool, err error) {
	node, _ := r.current()
	n, err := nodeLeaveScript.Run(ctx, r.rdb, []string{r.key(node, "users"), r.onlineKey, r.nodesKey()}, id.Format(userID), r.nodePrefix()).Int()
	return n == 1, err
}

// Online reports whether any node holds the user.
func (r *NodeRegistry) Online(ctx context.Context, userID int64) (bool, error) {
	return r.rdb.SIsMember(ctx, r.onlineKey, id.Format(userID)).Result()
}

// AcquireConn takes one of the user's max sockets across every live node.
func (r *NodeRegistry) AcquireConn(ctx context.Context, userID int64, max int) (bool, error) {
	node, _ := r.current()
	n, err := nodeAcquireScript.Run(ctx, r.rdb, []string{r.nodesKey(), r.key(node, "conns")}, id.Format(userID), max, r.nodePrefix()).Int()
	return n == 1, err
}

// ReleaseConn gives back a socket AcquireConn took.
func (r *NodeRegistry) ReleaseConn(ctx context.Context, userID int64) {
	node, _ := r.current()
	if err := nodeReleaseScript.Run(ctx, r.rdb, []string{r.key(node, "conns")}, id.Format(userID)).Err(); err != nil {
		logger.Warn("stargate", "release connection slot failed: user_id=%d: %v", userID, err)
	}
}

// ---- liveness --------------------------------------------------------------------------

// heartbeat renews this node; fresh is true when it had to (re)register.
func (r *NodeRegistry) heartbeat(ctx context.Context) (fresh bool, err error) {
	node, token := r.current()
	n, err := nodeHeartbeatScript.Run(ctx, r.rdb, []string{r.key(node, "alive"), r.nodesKey()}, token, int64(nodeTTL/time.Second), node).Int()
	return n == 0, err
}

// Start registers the node, synchronously so it is listed before the first socket joins,
// then keeps it alive and reaps dead nodes until ctx ends.
func (r *NodeRegistry) Start(ctx context.Context, hooks NodeHooks) error {
	if _, err := r.heartbeat(ctx); err != nil {
		return err
	}
	logger.Info("stargate", "gateway node %s registered", r.Node())
	safego.Go("stargate-nodes", func() {
		beat := time.NewTicker(nodeHeartbeat)
		reap := time.NewTicker(nodeReapEvery)
		prune := time.NewTicker(nodePruneEvery)
		defer beat.Stop()
		defer reap.Stop()
		defer prune.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
				r.beat(ctx, hooks)
			case <-reap.C:
				r.Reap(ctx, hooks)
			case <-prune.C:
				r.Prune(ctx, hooks)
			}
		}
	})
	// Users a gateway from before the registry left online, or a reaper that died mid-drain.
	safego.Go("stargate-nodes", func() { r.Prune(ctx, hooks) })
	return nil
}

// beat renews the node. Finding it gone means Redis lost it or another node reaped it (a
// stall longer than nodeTTL): its old id is left to drain like any dead node's, and this
// process registers again under a new one with what it actually holds.
func (r *NodeRegistry) beat(ctx context.Context, hooks NodeHooks) {
	fresh, err := r.heartbeat(ctx)
	if err != nil {
		logger.Warn("stargate", "node heartbeat failed: %v", err)
		return
	}
	if !fresh {
		return
	}
	old := r.Node()
	r.mu.Lock()
	r.node, r.token = newNodeID(), randomHex(8)
	r.mu.Unlock()
	if _, err := r.heartbeat(ctx); err != nil {
		logger.Warn("stargate", "node re-registration failed: %v", err)
		return
	}
	logger.Warn("stargate", "gateway node %s lost its registration; re-registered as %s", old, r.Node())
	if hooks.Local == nil {
		return
	}
	node, _ := r.current()
	for uid, conns := range hooks.Local() {
		first, err := r.Join(ctx, uid)
		if err != nil {
			continue
		}
		if conns > 0 {
			r.rdb.HSet(ctx, r.key(node, "conns"), id.Format(uid), conns)
		}
		if first && hooks.CameBack != nil {
			hooks.CameBack(ctx, uid)
		}
	}
}

// Reap claims every listed node whose heartbeat lapsed and drains every claimed one: its
// users leave (going offline when no node holds them) and its connections' activities go.
// Several nodes may reap at once; each user is popped by exactly one of them.
func (r *NodeRegistry) Reap(ctx context.Context, hooks NodeHooks) {
	nodes, err := r.rdb.SMembers(ctx, r.nodesKey()).Result()
	if err != nil {
		return
	}
	for _, n := range nodes {
		if ok, _ := nodeClaimScript.Run(ctx, r.rdb, []string{r.nodesKey(), r.deadKey()}, n, r.nodePrefix()).Int(); ok == 1 {
			logger.Info("stargate", "gateway node %s stopped answering; reaping it", n)
		}
	}
	dead, err := r.rdb.SMembers(ctx, r.deadKey()).Result()
	if err != nil {
		return
	}
	for _, n := range dead {
		r.drain(ctx, n, hooks)
	}
}

func (r *NodeRegistry) drain(ctx context.Context, node string, hooks NodeHooks) {
	if hooks.ConnectionsChanged != nil {
		if users, err := r.rdb.SMembers(ctx, r.key(node, "users")).Result(); err == nil {
			for _, raw := range users {
				if uid, err := id.Parse(raw); err == nil {
					hooks.ConnectionsChanged(ctx, uid)
				}
			}
		}
	}
	// Activities first: a user who goes offline below is announced without one anyway, and
	// one still online elsewhere should not keep showing a game a dead socket reported.
	if r.acts != nil {
		changed, err := r.acts.drainNode(ctx, node)
		if err != nil {
			logger.Warn("stargate", "draining node %s activities: %v", node, err)
		}
		if hooks.ActivityGone != nil {
			for _, uid := range changed {
				if on, err := r.Online(ctx, uid); err == nil && on {
					hooks.ActivityGone(ctx, uid)
				}
			}
		}
	}
	for {
		res, err := nodeDrainScript.Run(ctx, r.rdb,
			[]string{r.key(node, "users"), r.onlineKey, r.nodesKey(), r.deadKey()},
			node, r.nodePrefix(), nodeBatch).StringSlice()
		if err != nil {
			logger.Warn("stargate", "draining node %s: %v", node, err)
			return
		}
		if len(res) == 0 {
			return
		}
		for _, raw := range res[1:] {
			if uid, err := id.Parse(raw); err == nil && hooks.WentOffline != nil {
				hooks.WentOffline(ctx, uid)
			}
		}
		if res[0] == "1" {
			r.rdb.Del(ctx, r.key(node, "alive"), r.key(node, "acts"))
			return
		}
	}
}

// Prune drops from the online set users no node holds and reports them offline.
func (r *NodeRegistry) Prune(ctx context.Context, hooks NodeHooks) {
	var cursor uint64
	for {
		members, next, err := r.rdb.SScan(ctx, r.onlineKey, cursor, "", nodeBatch).Result()
		if err != nil {
			logger.Warn("stargate", "pruning the online set: %v", err)
			return
		}
		if len(members) > 0 {
			args := make([]interface{}, 0, len(members)+1)
			args = append(args, r.nodePrefix())
			for _, m := range members {
				args = append(args, m)
			}
			gone, err := nodePruneScript.Run(ctx, r.rdb, []string{r.onlineKey, r.nodesKey(), r.deadKey()}, args...).StringSlice()
			if err != nil {
				logger.Warn("stargate", "pruning the online set: %v", err)
				return
			}
			if len(gone) > 0 {
				logger.Info("stargate", "online set held %d user(s) no gateway has; marking them offline", len(gone))
			}
			for _, raw := range gone {
				if uid, err := id.Parse(raw); err == nil && hooks.WentOffline != nil {
					hooks.WentOffline(ctx, uid)
				}
			}
		}
		if next == 0 {
			return
		}
		cursor = next
	}
}

// Shutdown is a graceful stop, after the hub closed its sockets: they hold no slots any
// more, and the node's presence lapses a grace period from now unless its users reconnect
// elsewhere first - then it is reaped like a crashed node, only sooner.
func (r *NodeRegistry) Shutdown(ctx context.Context, grace time.Duration) {
	node, _ := r.current()
	pipe := r.rdb.Pipeline()
	pipe.Del(ctx, r.key(node, "conns"))
	pipe.Expire(ctx, r.key(node, "alive"), grace)
	if _, err := pipe.Exec(ctx); err != nil {
		logger.Warn("stargate", "node shutdown: %v", err)
	}
}

// Empty reports whether no other node is registered or draining: the whole gateway tier
// is starting from nothing (or upgrading from a version without the registry).
func (r *NodeRegistry) Empty(ctx context.Context) (bool, error) {
	node, _ := r.current()
	nodes, err := r.rdb.SMembers(ctx, r.nodesKey()).Result()
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if n != node {
			return false, nil
		}
	}
	dead, err := r.rdb.SCard(ctx, r.deadKey()).Result()
	return dead == 0, err
}
