package stargate

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

const redisPrefix = "stargate"

func redisChannel(typ, id string) string {
	return redisPrefix + ":" + typ + ":" + id
}

// PresenceNotifier is called when a client connects or disconnects.
// Implementations should update the user's presence in the DB and publish to friends.
type PresenceNotifier interface {
	OnConnect(ctx context.Context, userID int64)
	OnDisconnect(ctx context.Context, userID int64)
}

// ChannelAuthorizer decides whether a user may subscribe to (and therefore send
// into) a "space" channel - a room ID for PMs/group PMs, or a room ID for a space
// text/voice room. "user" channels never reach this: a client may only ever
// subscribe to its own user ID, which the Hub checks directly.
type ChannelAuthorizer interface {
	CanAccessRoom(ctx context.Context, userID int64, roomID string) (bool, error)
}

// ChannelScoper is optionally implemented by a ChannelAuthorizer: CanAccessChannel is
// CanAccessRoom that also says what the channel is - a room and its space (none for a PM or
// group PM), or a space's own channel - from the same reads. A subscription records it, so a
// client's op 2 sends, which name only a channel, carry the right space_id and room_id. An
// authorizer without it leaves those sends unscoped.
type ChannelScoper interface {
	CanAccessChannel(ctx context.Context, userID int64, channelID string) (bool, Scope, error)
}

const authzTimeout = 5 * time.Second

// presenceGrace delays marking a user offline after their last socket drops, so a brief
// disconnect (a backgrounded mobile browser, a network blip) that reconnects right away
// doesn't flicker them offline for everyone who can see them.
const presenceGrace = 10 * time.Second

type HubConfig struct {
	AutomaticIdle    *AutomaticIdleStore
	Redis            *redis.Client
	Region           string
	PresenceNotifier PresenceNotifier  // optional; if set, called on connect/disconnect
	Authorizer       ChannelAuthorizer // required to allow "space" subscriptions; nil denies all of them
	// Nodes is the gateway node registry (nodes.go), when several gateways may share the
	// instance; it makes the per-account connection cap span all of them. Optional.
	Nodes *NodeRegistry
	// ConnCap is the opt-in Scylla SERIAL per-account connection cap (REGIONAL_SCYLLA_LIMITS=true).
	// When set, it enforces maxConnectionsPerUser globally across regions and fails closed
	// on Scylla errors rather than falling back to Redis or local-only counts.
	ConnCap *cluster.ScyllaConnCap
	// MaxConnsPerUser overrides maxConnectionsPerUser when > 0.
	MaxConnsPerUser int
	// EventBus is the opt-in Scylla cross-region event bus (REGIONAL_SCYLLA_EVENT_BUS=true).
	// When set, the gateway tails remote-region events from Scylla so each region can run
	// its own independent Redis without losing cross-region delivery or invalidations.
	EventBus *cluster.ScyllaEventBus
}

func NewHub(redis *redis.Client, region string) *Hub {
	return NewHubWithConfig(HubConfig{Redis: redis, Region: region})
}

func NewHubWithConfig(cfg HubConfig) *Hub {
	if cfg.Region == "" {
		cfg.Region = "default"
	}
	h := &Hub{
		region:            cfg.Region,
		idle:              cfg.AutomaticIdle,
		roomRecheckSlots:  make(chan struct{}, 32),
		redis:             cfg.Redis,
		presenceNotify:    cfg.PresenceNotifier,
		authorizer:        cfg.Authorizer,
		nodes:             cfg.Nodes,
		connCap:           cfg.ConnCap,
		maxConnsPerUser:   cfg.MaxConnsPerUser,
		localNodeID:       newNodeID(),
		eventBus:          cfg.EventBus,
		busHealthy:        true,
		clients:           make(map[*Client]struct{}),
		byUser:            make(map[int64]map[*Client]struct{}),
		subs:              make(map[string]map[*Client]struct{}),
		pendingOffline:    make(map[int64]int64),
		grace:             presenceGrace,
		activityRefill:    activityRefillInterval,
		activityRetry:     activityRetryDelay,
		activityKeepalive: activityKeepaliveInterval,
	}
	return h
}

type Hub struct {
	region string
	// Caps opt-in periodic permission reads across this gateway process.
	roomRecheckSlots chan struct{}
	redis            *redis.Client
	presenceNotify   PresenceNotifier
	idle             *AutomaticIdleStore
	authorizer       ChannelAuthorizer
	nodes            *NodeRegistry
	connCap          *cluster.ScyllaConnCap
	maxConnsPerUser  int
	localNodeID      string
	eventBus         *cluster.ScyllaEventBus
	busHealthy       bool
	clients          map[*Client]struct{}
	byUser           map[int64]map[*Client]struct{}  // userID -> live sockets (O(1) lookups)
	subs             map[string]map[*Client]struct{} // channel -> clients
	subMu            sync.RWMutex
	regMu            sync.RWMutex
	// pendingOffline holds the generation of the latest scheduled offline per user (grace
	// period); a reconnect deletes the entry to cancel it. Guarded by regMu.
	pendingOffline map[int64]int64
	offlineGen     int64
	// eventReady and eventEpoch are guarded by regMu. Admission must finish in the
	// same uninterrupted subscription epoch in which authentication started.
	eventReady bool
	eventEpoch uint64

	// grace is presenceGrace: how long a user's last socket is gone before they go offline,
	// and how long a closed connection's activity outlives it, so a reconnect flickers
	// neither. activityRefill is op 9's token interval, activityRetry the wait before a
	// failed activity write is tried again, activityKeepalive how often a held activity is
	// renewed. All are fields only so tests can shorten them.
	grace             time.Duration
	activityRefill    time.Duration
	activityRetry     time.Duration
	activityKeepalive time.Duration

	// reauthing holds the users with an authorization pass running, and what arrived during
	// it for one more pass to check (see queueAuth). Guarded by reauthMu.
	reauthMu  sync.Mutex
	reauthing map[int64]*authWork
	// grantSeq numbers the server's grants (grant.go); a pass notes it before it reads.
	grantSeq atomic.Uint64
}

// authorizeSubscribe reports whether userID may subscribe to (and send into) typ:id.
// "user" channels carry private per-user events (relationship requests, new PMs,
// read receipts, true presence) so a client may only ever subscribe to its own.
// "space" channels carry room/PM events, gated on room participation or space
// membership via the injected ChannelAuthorizer, which may also say what the channel is
// (the scope; nil when it cannot - see ChannelScoper).
func (h *Hub) authorizeSubscribe(ctx context.Context, userID int64, typ, id string) (bool, *Scope) {
	ok, sc, err := h.checkSubscribeScope(ctx, userID, typ, id)
	if err != nil {
		logger.Err("stargate", err, map[string]any{"user_id": userID, "room_id": id})
		return false, nil
	}
	return ok, sc
}

// checkSubscribe is authorizeSubscribe with a failed check told apart from a refusal: a new
// subscription fails closed on either, but one already held is dropped only on a refusal.
func (h *Hub) checkSubscribe(ctx context.Context, userID int64, typ, id string) (bool, error) {
	ok, _, err := h.checkSubscribeScope(ctx, userID, typ, id)
	return ok, err
}

// checkSubscribeScope is checkSubscribe that also returns what an allowed "space" channel is,
// when the authorizer is a ChannelScoper (nil otherwise).
func (h *Hub) checkSubscribeScope(ctx context.Context, userID int64, typ, id string) (bool, *Scope, error) {
	switch typ {
	case "user":
		return id == strconv.FormatInt(userID, 10), nil, nil
	case "space":
		if h.authorizer == nil {
			logger.Warn("stargate", "no ChannelAuthorizer configured; denying space subscription for user_id=%d", userID)
			return false, nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, authzTimeout)
		defer cancel()
		if scoper, ok := h.authorizer.(ChannelScoper); ok {
			allowed, sc, err := scoper.CanAccessChannel(ctx, userID, id)
			if err != nil || !allowed {
				return false, nil, err
			}
			return true, &sc, nil
		}
		ok, err := h.authorizer.CanAccessRoom(ctx, userID, id)
		return ok, nil, err
	default:
		return false, nil, nil
	}
}

func (h *Hub) Run(ctx context.Context) {
	safego.Go("stargate", func() { h.redisReceiver(ctx) })
	if h.eventBus != nil {
		safego.Go("stargate-eventbus", func() { h.eventBusReceiver(ctx) })
	}
}

// Ready reports whether the gateway has a confirmed, uninterrupted event subscription
// (and, when REGIONAL_SCYLLA_EVENT_BUS is enabled, a healthy Scylla event-bus tail).
func (h *Hub) Ready() bool {
	_, ready := h.admissionEpoch()
	return ready
}

func (h *Hub) admissionEpoch() (uint64, bool) {
	h.regMu.RLock()
	defer h.regMu.RUnlock()
	return h.eventEpoch, h.eventReady && h.busHealthy
}

func (h *Hub) subscriptionConfirmed() {
	h.regMu.Lock()
	h.eventReady = true
	h.regMu.Unlock()
}

// Shutdown also fences admissions already authenticating. A Pub/Sub interruption uses
// the same fence: Redis cannot replay missed revocations, so no old socket may survive
// into the next subscription. Reconnection must authenticate and assemble READY again.
func (h *Hub) Shutdown() {
	h.regMu.Lock()
	h.eventReady = false
	h.eventEpoch++
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.regMu.Unlock()
	for _, c := range targets {
		c.hangUp()
	}
	if len(targets) > 0 {
		logger.Info("stargate", "event stream fence closed %d active connection(s)", len(targets))
	}
}

func (h *Hub) redisReceiver(ctx context.Context) {
	defer h.Shutdown()
	backoff := 100 * time.Millisecond
	for ctx.Err() == nil {
		err := h.receiveSubscription(ctx)
		h.Shutdown()
		if ctx.Err() != nil {
			return
		}
		logger.Warn("stargate", "event subscription interrupted: %v; retrying in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}

const (
	// eventBusPollInterval is how often this region's own replica is read, which is what an
	// event normally arrives through; eventBusSweepInterval how often a quorum is, which finds
	// what the replica missed and is the health check of the bus.
	eventBusPollInterval  = 50 * time.Millisecond
	eventBusSweepInterval = time.Second
	eventBusFenceAfter    = 5 * time.Second
	// Events are not visible in the order of their ids: one made earlier in another region can
	// arrive after a later one. So no read starts where the last ended - each looks back, a
	// poll briefly and a sweep past the slowest write, and what was seen already is skipped.
	eventBusPollOverlap  = 2 * time.Second
	eventBusSweepOverlap = 20 * time.Second
)

// fenceEventBus drops active connections and refuses new admissions when the Scylla
// cross-region event bus is unavailable, without disturbing redisReceiver's eventReady flag.
func (h *Hub) fenceEventBus() {
	h.regMu.Lock()
	h.busHealthy = false
	h.eventEpoch++
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.regMu.Unlock()
	for _, c := range targets {
		c.hangUp()
	}
	if len(targets) > 0 {
		logger.Info("stargate", "scylla event bus fence closed %d active connection(s)", len(targets))
	}
}

// busReader reads the event bus with a look back, handing out each event once.
type busReader struct {
	region string
	floor  time.Time // nothing from before it: this gateway was not listening yet
	seen   map[gocql.UUID]time.Time
}

type busRead func(ctx context.Context, bucket int64, after gocql.UUID) ([]cluster.GatewayBusEvent, error)

// read returns the events of the last back, seen ones included.
func (r *busReader) read(ctx context.Context, get busRead, now time.Time, back time.Duration) ([]cluster.GatewayBusEvent, error) {
	from := now.Add(-back)
	if from.Before(r.floor) {
		from = r.floor
	}
	var out []cluster.GatewayBusEvent
	// A little ahead as well, for a writer whose clock is.
	for b := cluster.EventBusBucket(from); b <= cluster.EventBusBucket(now.Add(2*time.Second)); b++ {
		events, err := get(ctx, b, gocql.MinTimeUUID(from))
		if err != nil {
			return nil, err
		}
		out = append(out, events...)
	}
	return out, nil
}

// fresh keeps the events of other regions not handed out before.
func (r *busReader) fresh(events []cluster.GatewayBusEvent, now time.Time) []cluster.GatewayBusEvent {
	var out []cluster.GatewayBusEvent
	for _, ev := range events {
		if ev.OriginRegion == r.region || ev.EventID.Time().Before(r.floor) {
			continue
		}
		if _, dup := r.seen[ev.EventID]; dup {
			continue
		}
		r.seen[ev.EventID] = now
		out = append(out, ev)
	}
	return out
}

// forget drops ids no read can return again.
func (r *busReader) forget(now time.Time) {
	for id := range r.seen {
		if now.Sub(id.Time()) > 2*eventBusSweepOverlap {
			delete(r.seen, id)
		}
	}
}

func (h *Hub) eventBusReceiver(ctx context.Context) {
	reader := &busReader{region: h.region, floor: time.Now().UTC(), seen: map[gocql.UUID]time.Time{}}
	deliver := func(events []cluster.GatewayBusEvent) {
		for _, ev := range reader.fresh(events, time.Now()) {
			msg := &redis.Message{Channel: ev.Channel, Payload: string(ev.Payload)}
			if !h.remotePresence(msg) {
				h.handleRedisMessage(msg)
			}
		}
	}
	type sweep struct {
		events []cluster.GatewayBusEvent
		err    error
	}
	swept := make(chan sweep, 1)
	sweeping := false
	var lastSweep, failSince time.Time
	fenced := false

	ticker := time.NewTicker(eventBusPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case res := <-swept:
			sweeping = false
			now := time.Now().UTC()
			if res.err != nil {
				if ctx.Err() != nil {
					return
				}
				if failSince.IsZero() {
					failSince = now
				}
				if !fenced && now.Sub(failSince) >= eventBusFenceAfter {
					fenced = true
					h.fenceEventBus()
					logger.Warn("stargate", "scylla event bus unhealthy for %s (%v); fenced gateway", now.Sub(failSince).Round(time.Millisecond), res.err)
				}
				continue
			}
			failSince = time.Time{}
			if fenced {
				// Every socket was closed, and a new one starts from a fresh READY.
				fenced = false
				reader.floor = now
				h.regMu.Lock()
				h.busHealthy = true
				h.regMu.Unlock()
				logger.Info("stargate", "scylla event bus recovered; resumed readiness")
				continue
			}
			deliver(res.events)
			reader.forget(now)
		case <-ticker.C:
			now := time.Now().UTC()
			if !sweeping && now.Sub(lastSweep) >= eventBusSweepInterval {
				sweeping, lastSweep = true, now
				from := *reader // the floor may move while this runs; fresh checks it again
				safego.Go("stargate-eventbus", func() {
					var res sweep
					res.err = errors.New("sweep did not finish")
					defer func() { swept <- res }()
					sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					res.events, res.err = from.read(sctx, h.eventBus.Poll, now, eventBusSweepOverlap)
				})
			}
			if fenced {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, time.Second)
			// A failure here is left to the sweep, which reads the same events.
			events, err := reader.read(pctx, h.eventBus.PollLocal, now, eventBusPollOverlap)
			cancel()
			if err == nil {
				deliver(events)
			}
		}
	}
}

func (h *Hub) receiveSubscription(ctx context.Context) error {
	pubsub := h.redis.PSubscribe(ctx, redisPrefix+":*")
	defer pubsub.Close()
	pingCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Read directly instead of Channel: its automatic reconnect and bounded queue can
	// hide gaps (including dropped messages) from the application. A read error ends
	// this subscription. Pings keep idle connections alive; a blackhole times out.
	safego.Go("stargate", func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				_ = pubsub.Close()
				return
			case <-ticker.C:
				if err := pubsub.Ping(pingCtx); err != nil {
					_ = pubsub.Close()
					return
				}
			}
		}
	})
	for {
		msg, err := pubsub.ReceiveTimeout(ctx, 10*time.Second)
		if err != nil {
			return err
		}
		switch msg := msg.(type) {
		case *redis.Subscription:
			// Ping can itself reconnect internally: a second subscription confirmation
			// is a new epoch too, even if Receive has not returned an error yet.
			h.Shutdown()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			h.subscriptionConfirmed()
		case *redis.Message:
			if h.Ready() {
				h.handleRedisMessage(msg)
			}
		}
	}
}

// handleRedisMessage processes a message from Redis and fans out to local subscribers
func (h *Hub) handleRedisMessage(msg *redis.Message) {
	// Fast path: skip JSON unmarshaling entirely when no local socket subscribes to this
	// channel (every connected user holds user:<id> and their space:<id> channels).
	if msg.Channel != "" {
		h.subMu.RLock()
		n := len(h.subs[msg.Channel])
		h.subMu.RUnlock()
		if n == 0 {
			return
		}
	}

	var env RedisEnvelope
	if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil {
		logger.Warn("stargate", "invalid redis message: %v", err)
		return
	}

	// Don't echo back to sender if from same region

	// env.SpaceID / env.UserID are the routing channel (see RedisEnvelope), never the ids the
	// frame carries.
	var channel string
	if env.SpaceID != "" {
		channel = redisChannel("space", env.SpaceID)
	} else if env.UserID != "" {
		channel = redisChannel("user", env.UserID)
	} else {
		return
	}

	// Internal recovery control is never a client event or a client-granted scope.
	if env.Type == roomStateInvalidate {
		roomRoute := env.UserID == "" && env.SpaceID != "" && env.ScopeRoomID == env.SpaceID
		userRoute := env.UserID != "" && env.SpaceID == ""
		if env.From != 0 || !env.Scoped || env.ScopeRoomID == "" || (!roomRoute && !userRoute) || len(env.Subscribe) != 0 || msg.Channel != channel {
			return
		}
		h.subMu.RLock()
		var affected []*Client
		for c := range h.subs[channel] {
			affected = append(affected, c)
		}
		h.subMu.RUnlock()
		for _, c := range affected {
			c.hangUp()
		}
		return
	}

	event := EventPayload{
		Type:   env.Type,
		UserID: env.UserID,
		Data:   env.Data,
		Origin: env.Origin,
		Region: env.Region,
	}
	if env.Scoped {
		event.SpaceID, event.RoomID = env.ScopeSpaceID, env.ScopeRoomID
	} else {
		// A publisher that predates scopes (an API binary one release behind, mid-upgrade)
		// names only its channel; both ids carry that, as they always did.
		event.SpaceID, event.RoomID = env.SpaceID, env.SpaceID
	}

	h.subMu.RLock()
	clients, ok := h.subs[channel]
	h.subMu.RUnlock()

	if !ok || len(clients) == 0 {
		return
	}

	raw, _ := json.Marshal(map[string]interface{}{
		"op": OpEvent,
		"t":  event.Type,
		"d":  event,
	})

	// Only the server grants channels; a client's op 2 relay never carries a list.
	granting := env.From == 0 && len(env.Subscribe) > 0
	var recipients []*Client
	h.subMu.RLock()
	for c := range clients {
		if c.bot && env.BotsBlind {
			c.deliver(forBot(event, c.userID))
		} else {
			c.deliver(raw)
		}
		if granting {
			recipients = append(recipients, c)
		}
	}
	h.subMu.RUnlock()
	// Before the next message is read, so nothing published after the grant can miss them.
	if granting {
		h.grant(&env, recipients, env.SpaceID == "")
	}

	// A revoked session (the account was banned, or signed out everywhere) must not keep
	// a live socket: the API already refuses its token, but this connection was
	// authenticated once at upgrade and would otherwise stay subscribed until it dropped
	// on its own. Deliver the event first so the client can say why, then close.
	if env.Type == "SESSION_REVOKED" && env.UserID != "" {
		if uid, err := strconv.ParseInt(env.UserID, 10, 64); err == nil {
			time.AfterFunc(500*time.Millisecond, func() { h.disconnectUser(uid) })
		}
	}
	// The same for one session, that of a device removed from the account.
	if env.Type == DeviceRevokedEvent && env.UserID != "" {
		if uid, sid, ok := endedSession(&env); ok {
			time.AfterFunc(500*time.Millisecond, func() { h.disconnectSession(uid, sid) })
		}
	}
	// A subscription is authorized once, when it is made; membership is what authorized a
	// space or room, so losing it must end the subscription too, or a kicked or banned
	// member keeps streaming the room. The API tells the user themselves about every such
	// loss on their own channel: SPACE_LEAVE (kick, ban, leave), ROOM_LEAVE (removed from a
	// group PM), SPACE_ROOM_DELETE (an override or sync change took their View away), and
	// THREAD_MEMBER_UPDATE / THREAD_DELETE (removed from or lost access to a private thread).
	if env.UserID != "" && (env.Type == "SPACE_LEAVE" || env.Type == "ROOM_LEAVE" || env.Type == "SPACE_ROOM_DELETE" || env.Type == "THREAD_MEMBER_UPDATE" || env.Type == "THREAD_DELETE") {
		if uid, err := strconv.ParseInt(env.UserID, 10, 64); err == nil {
			h.queueReauthorize(uid)
		}
	}
}

// forBot is the frame of a message a bot gets without its text.
func forBot(event EventPayload, botID int64) []byte {
	if data, ok := event.Data.(map[string]interface{}); ok {
		data = maps.Clone(data)
		if ref, ok := data["referenced_message"].(map[string]interface{}); ok {
			data["referenced_message"] = maps.Clone(ref)
		}
		HideText(data, strconv.FormatInt(botID, 10))
		event.Data = data
	} else {
		event.Data = nil
	}
	raw, _ := json.Marshal(map[string]interface{}{"op": OpEvent, "t": event.Type, "d": event})
	return raw
}

// authWork is what arrived for a user while a pass of theirs was running: all asks for every
// subscription to be re-checked (a loss), grants for just those channels (the server granted
// them; grant.go).
type authWork struct {
	all    bool
	grants map[string]struct{}
}

// queueReauthorize re-checks every subscription a user's sockets hold (reauthorizeUser).
func (h *Hub) queueReauthorize(userID int64) {
	h.queueAuth(userID, true, nil)
}

// queueAuth runs a user's checks at most one pass at a time: a role change can send a member
// a SPACE_ROOM_DELETE for several rooms at once, and each pass re-checks every subscription
// they hold, so events that arrive during a pass share one more pass. Grants and losses go
// through the same worker, in order, so a check of a grant never races a check of a loss.
func (h *Hub) queueAuth(userID int64, all bool, grants []string) {
	h.reauthMu.Lock()
	if w, running := h.reauthing[userID]; running {
		w.add(all, grants)
		h.reauthMu.Unlock()
		return
	}
	if h.reauthing == nil {
		h.reauthing = map[int64]*authWork{}
	}
	pending := &authWork{} // what arrives while this worker runs
	h.reauthing[userID] = pending
	next := &authWork{}
	next.add(all, grants)
	h.reauthMu.Unlock()
	safego.Go("stargate", func() {
		defer func() {
			// After a panic too, or the user's checks would never run again; never a newer
			// worker's entry.
			h.reauthMu.Lock()
			if h.reauthing[userID] == pending {
				delete(h.reauthing, userID)
			}
			h.reauthMu.Unlock()
		}()
		for {
			h.authorizeHeld(userID, next.all, next.grants)
			h.reauthMu.Lock()
			if !pending.all && len(pending.grants) == 0 {
				delete(h.reauthing, userID)
				h.reauthMu.Unlock()
				return
			}
			next = &authWork{all: pending.all, grants: pending.grants}
			pending.all, pending.grants = false, nil
			h.reauthMu.Unlock()
		}
	})
}

func (w *authWork) add(all bool, grants []string) {
	w.all = w.all || all
	for _, id := range grants {
		if w.grants == nil {
			w.grants = make(map[string]struct{}, len(grants))
		}
		w.grants[id] = struct{}{}
	}
}

// authBusy reports whether a pass for the user is running or queued.
func (h *Hub) authBusy(userID int64) bool {
	h.reauthMu.Lock()
	defer h.reauthMu.Unlock()
	_, busy := h.reauthing[userID]
	return busy
}

// reauthorizeUser re-runs the authorizer over every "space:" subscription the user's local
// sockets hold and drops the ones it now refuses.
func (h *Hub) reauthorizeUser(userID int64) {
	h.authorizeHeld(userID, true, nil)
}

// authorizeHeld checks the "space:" subscriptions the user's local sockets hold - every one
// when all is set, otherwise just the granted ones - and drops those the authorizer now
// refuses. Each distinct id is checked once, and one whose check fails rather than refuses is
// kept: a timeout is not a lost permission. A channel granted again after this pass began is
// never dropped by it (its read may predate the grant); the grant's own check follows.
func (h *Hub) authorizeHeld(userID int64, all bool, grants map[string]struct{}) {
	since := h.grantSeq.Load()
	h.regMu.RLock()
	var targets []*Client
	for c := range h.clients {
		if c.userID == userID {
			targets = append(targets, c)
		}
	}
	h.regMu.RUnlock()
	if len(targets) == 0 {
		return
	}
	type verdict struct {
		allowed bool
		scope   *Scope
	}
	ctx := context.Background()
	verdicts := map[string]verdict{}
	dropped := 0
	for _, c := range targets {
		for _, k := range c.listSubs() {
			typ, id, ok := strings.Cut(k, ":")
			if !ok || typ != "space" {
				continue
			}
			if _, granted := grants[id]; !all && !granted {
				continue
			}
			v, seen := verdicts[id]
			if !seen {
				ok, sc, err := h.checkSubscribeScope(ctx, userID, "space", id)
				if err != nil {
					logger.Warn("stargate", "kept subscription %s for user_id=%d: check failed: %v", id, userID, err)
				}
				v = verdict{allowed: ok || err != nil, scope: sc}
				verdicts[id] = v
			}
			if v.allowed {
				c.settleGrant(id, since, v.scope)
				continue
			}
			if h.revoke(c, id, since) {
				dropped++
			}
		}
	}
	if dropped > 0 {
		logger.Info("stargate", "dropped %d subscription(s) user_id=%d no longer holds", dropped, userID)
	}
}

func (h *Hub) maxConns() int {
	if h.maxConnsPerUser > 0 {
		return h.maxConnsPerUser
	}
	return maxConnectionsPerUser
}

func (h *Hub) nodeID() string {
	if h.nodes != nil {
		return h.nodes.Node()
	}
	return h.localNodeID
}

// acquireConn takes one of the account's maxConnectionsPerUser sockets, across every gateway
// when there is a registry or Scylla ConnCap. When ConnCap is configured (REGIONAL_SCYLLA_LIMITS),
// Scylla errors fail closed rather than falling back to a local-only count.
func (h *Hub) acquireConn(ctx context.Context, userID int64) (ok, counted bool) {
	capLimit := h.maxConns()
	if h.connCap != nil {
		ok, err := h.connCap.Acquire(ctx, userID, h.nodeID(), capLimit, nodeTTL)
		if err != nil {
			logger.Warn("stargate", "scylla connection cap check failed (failing closed): user_id=%d: %v", userID, err)
			return false, false
		}
		return ok, ok
	}
	if h.nodes != nil {
		ok, err := h.nodes.AcquireConn(ctx, userID, capLimit)
		if err == nil {
			return ok, ok
		}
		logger.Warn("stargate", "connection cap check failed, using this gateway's count: %v", err)
	}
	return h.connectionsFor(userID) < capLimit, false
}

// releaseConn gives back a slot acquireConn counted.
func (h *Hub) releaseConn(userID int64) {
	if h.connCap != nil {
		ctx, cancel := context.WithTimeout(context.Background(), authzTimeout)
		defer cancel()
		if err := h.connCap.Release(ctx, userID, h.nodeID()); err != nil {
			logger.Warn("stargate", "scylla release connection slot failed: user_id=%d: %v", userID, err)
		}
		return
	}
	if h.nodes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), authzTimeout)
	defer cancel()
	h.nodes.ReleaseConn(ctx, userID)
}

// StartConnCapRenewal periodically renews Scylla connection-cap leases for users
// currently holding live sockets on this gateway.
func (h *Hub) StartConnCapRenewal(ctx context.Context) {
	if h.connCap == nil {
		return
	}
	safego.Go("stargate-conncap", func() {
		ticker := time.NewTicker(nodeHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				node := h.nodeID()
				for uid, conns := range h.LocalPresence() {
					if conns <= 0 {
						continue
					}
					rctx, cancel := context.WithTimeout(ctx, authzTimeout)
					if err := h.connCap.Renew(rctx, uid, node, nodeTTL); err != nil {
						logger.Warn("stargate", "scylla connection cap renew failed: user_id=%d: %v", uid, err)
					}
					cancel()
				}
			}
		}
	})
}

// LocalPresence lists the users present on this gateway: live sockets per user, and 0 for
// one whose last socket is in its grace period (still present, as far as others can tell).
func (h *Hub) LocalPresence() map[int64]int {
	h.regMu.RLock()
	defer h.regMu.RUnlock()
	out := make(map[int64]int, len(h.byUser)+len(h.pendingOffline))
	for uid, set := range h.byUser {
		out[uid] = len(set)
	}
	for uid := range h.pendingOffline {
		if _, ok := out[uid]; !ok {
			out[uid] = 0
		}
	}
	return out
}

// connectionsFor counts a user's live sockets on this gateway.
func (h *Hub) connectionsFor(userID int64) int {
	h.regMu.RLock()
	defer h.regMu.RUnlock()
	return len(h.byUser[userID])
}

// disconnectUser closes every socket a user holds; readPump's exit does the unregister.
func (h *Hub) disconnectUser(userID int64) {
	h.regMu.RLock()
	set := h.byUser[userID]
	targets := make([]*Client, 0, len(set))
	for c := range set {
		targets = append(targets, c)
	}
	h.regMu.RUnlock()
	for _, c := range targets {
		c.hangUp()
	}
	if len(targets) > 0 {
		logger.Info("stargate", "closed %d connection(s) for revoked user_id=%d", len(targets), userID)
	}
}

// disconnectSession closes the connections of one of a user's sessions.
func (h *Hub) disconnectSession(userID, sessionID int64) {
	h.regMu.RLock()
	var targets []*Client
	for c := range h.byUser[userID] {
		if c.sessionID == sessionID {
			targets = append(targets, c)
		}
	}
	h.regMu.RUnlock()
	for _, c := range targets {
		c.hangUp()
	}
	if len(targets) > 0 {
		logger.Info("stargate", "closed %d connection(s) of a removed device of user_id=%d", len(targets), userID)
	}
}

// hasOtherClientLocked returns true if there is another connected client for the same user.
// Caller must hold h.regMu.
func (h *Hub) hasOtherClientLocked(userID int64, exclude *Client) bool {
	for cl := range h.byUser[userID] {
		if cl != exclude {
			return true
		}
	}
	return false
}

// hasAnyClientLocked reports whether the user has at least one connected client.
func (h *Hub) hasAnyClientLocked(userID int64) bool {
	return len(h.byUser[userID]) > 0
}

func (h *Hub) register(c *Client) {
	h.registerAtEpoch(c, nil)
}

func (h *Hub) registerAtEpoch(c *Client, epoch *uint64) bool {
	h.regMu.Lock()
	if epoch != nil && (!h.eventReady || h.eventEpoch != *epoch) {
		h.regMu.Unlock()
		return false
	}
	had := h.hasAnyClientLocked(c.userID)
	h.clients[c] = struct{}{}
	if h.byUser[c.userID] == nil {
		h.byUser[c.userID] = make(map[*Client]struct{})
	}
	h.byUser[c.userID][c] = struct{}{}
	_, wasPending := h.pendingOffline[c.userID]
	delete(h.pendingOffline, c.userID) // a reconnect cancels a pending offline
	h.regMu.Unlock()
	c.refreshAutomaticIdle()
	logger.Info("stargate", "client connected: user_id=%d", c.userID)
	// OnConnect only on a genuine offline->online transition: not for a second device (the
	// user is already online) and not for a reconnect within the grace window (they never
	// actually went offline, so no PRESENCE_UPDATE is needed).
	if h.presenceNotify != nil && !had && !wasPending {
		uid := c.userID
		safego.Go("stargate", func() { h.presenceNotify.OnConnect(context.Background(), uid) })
	}
	return true
}

func (h *Hub) unregister(c *Client) {
	userID, connID := c.userID, c.connID
	// From here on nothing is written for the connection's activity. dirty: the store may
	// still hold an entry for it, which goes after the same grace a status gets, so a
	// socket that reconnects right away (and re-reports) never shows the game ending.
	dirty := c.closeActivity()
	h.regMu.Lock()
	delete(h.clients, c)
	if set := h.byUser[userID]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.byUser, userID)
		}
	}
	// Only schedule offline when no other clients for this user remain.
	hasOther := h.hasOtherClientLocked(userID, c)
	var gen int64 = -1
	if h.presenceNotify != nil && !hasOther {
		h.offlineGen++
		gen = h.offlineGen
		h.pendingOffline[userID] = gen
	}
	h.regMu.Unlock()

	// The user keeps another socket (or nothing here tracks presence): the entry is cleared
	// on its own timer, and the change published to the user's other sockets' audience.
	if dirty && gen < 0 {
		h.scheduleActivityCleanup(userID, connID)
	}

	// Grace period before going offline (see presenceGrace). A reconnect within the window
	// deletes the map entry in register(); a newer disconnect bumps the generation - either
	// way this timer then no-ops, so only the last disconnect that is still pending fires.
	if gen >= 0 {
		time.AfterFunc(h.grace, func() {
			h.regMu.Lock()
			cur, ok := h.pendingOffline[userID]
			act := ok && cur == gen && !h.hasAnyClientLocked(userID)
			if act {
				delete(h.pendingOffline, userID)
			}
			h.regMu.Unlock()
			if dirty {
				if act {
					// Going offline: the entry goes first, unannounced. The offline below
					// carries no activity, and an activity publish built from the user
					// record - still online until OnDisconnect writes it - could land after
					// that offline, here or on another instance, and show them online again.
					safego.Run("stargate", func() { h.clearConnActivity(userID, connID, 1) })
				} else {
					// Back (or gone again, with a newer timer pending): an ordinary cleanup,
					// which publishes only while the user has a socket.
					h.activityCleanupAfter(0, userID, connID, 1)
				}
			}
			if act {
				h.presenceNotify.OnDisconnect(context.Background(), userID)
			}
		})
	}

	// Unsubscribe from all Redis channels this client was in. Marked gone first, so a grant
	// on the receive loop either lands in this list or is not made at all.
	c.mu.Lock()
	c.gone = true
	c.mu.Unlock()
	subs := c.listSubs()
	if len(subs) > 0 {
		h.subMu.Lock()
		for _, sub := range subs {
			// sub is "space:123" or "user:456" -> redis channel "stargate:space:123"
			ch := redisPrefix + ":" + sub
			if m, ok := h.subs[ch]; ok {
				delete(m, c)
				if len(m) == 0 {
					delete(h.subs, ch)
				}
			}
		}
		h.subMu.Unlock()
	}

	close(c.send)
	if c.slotCounted {
		h.releaseConn(userID)
	}
	c.closeAutomaticIdle()
	logger.Info("stargate", "client disconnected: user_id=%d", c.userID)
}

func (h *Hub) subscribe(c *Client, typ, id string) {
	ch := redisChannel(typ, id)
	h.subMu.Lock()
	if h.subs[ch] == nil {
		h.subs[ch] = make(map[*Client]struct{})
	}
	h.subs[ch][c] = struct{}{}
	h.subMu.Unlock()
}

func (h *Hub) unsubscribe(c *Client, typ, id string) {
	ch := redisChannel(typ, id)
	h.subMu.Lock()
	if m, ok := h.subs[ch]; ok {
		delete(m, c)
		if len(m) == 0 {
			delete(h.subs, ch)
		}
	}
	h.subMu.Unlock()
}

func (h *Hub) publish(c *Client, typ, id string, payload map[string]interface{}) {
	env := RedisEnvelope{
		Type:    "MESSAGE",
		SpaceID: id,
		From:    c.userID,
		Data:    payload,
		Origin:  "",
		Region:  h.region,
	}
	if typ == "user" {
		env.SpaceID = ""
		env.UserID = id
	} else if sc, ok := c.scopeOf(id); ok {
		// The client names a channel; what it is was recorded when the subscription was
		// authorized. A channel subscribed without one goes out unscoped.
		env.Scoped = true
		if sc.SpaceID != 0 {
			env.ScopeSpaceID = strconv.FormatInt(sc.SpaceID, 10)
		}
		if sc.RoomID != 0 {
			env.ScopeRoomID = strconv.FormatInt(sc.RoomID, 10)
		}
	}

	raw, err := json.Marshal(env)
	if err != nil {
		return
	}

	ch := redisChannel(typ, id)
	if err := h.redis.Publish(context.Background(), ch, raw).Err(); err != nil {
		logger.Err("stargate", err, map[string]any{"channel": ch})
	}
}
