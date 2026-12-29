package stargate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/safego"

	"github.com/StrafeChat/equinox/internal/weborigin"
)

// SessionResolver validates a token hash and returns user + session or error. When it
// also implements BotResolver, `Authorization: Bot <token>` connections are accepted.
type SessionResolver interface {
	Resolve(ctx context.Context, tokenHash string) (*auth.User, *auth.Session, error)
}

// BotResolver validates a hashed bot token and returns the bot account (nil = unknown).
type BotResolver interface {
	ResolveBot(ctx context.Context, tokenHash string) (*auth.User, error)
}

// Server runs the WebSocket server at /events. Use a separate process/domain
// (e.g. stargate.strafe.chat/events).
type Server struct {
	hub       *Hub
	resolve   SessionResolver
	readyData ReadyDataProvider
	upgrade   *websocket.Upgrader
	// Test-overridable timings; production revalidates even without a Pub/Sub revoke.
	recheckInterval time.Duration
	recheckTimeout  time.Duration
	recheckRooms    bool
	botConn         func(botID int64, ended string)
}

// ReadyDataProvider fetches initial data (rooms, relationships, spaces, space_rooms) for the READY payload.
// If nil, only user and session_id are sent.
type ReadyDataProvider interface {
	GetReadyData(ctx context.Context, userID int64) (*ReadyData, error)
}

// ServerConfig configures the WebSocket server.
type ServerConfig struct {
	Hub               *Hub
	Resolver          SessionResolver
	ReadyDataProvider ReadyDataProvider
	AllowedOrigins    []string // nil/empty = allow all
	ReadBufferSize    int
	WriteBufferSize   int
	RecheckRooms      bool // opt-in staging: periodically revalidate held room/space channels
	// BotConnection is told of a bot's connection once it is ready, with "", and again when it
	// is over, with an End*.
	BotConnection func(botID int64, ended string)
}

func NewServer(cfg ServerConfig) *Server {
	upgrader := &websocket.Upgrader{
		ReadBufferSize:  cfg.ReadBufferSize,
		WriteBufferSize: cfg.WriteBufferSize,
		// Pool write buffers across connections so idle sockets don't pin 4 KB each.
		WriteBufferPool: &sync.Pool{},
		CheckOrigin: func(r *http.Request) bool {
			if len(cfg.AllowedOrigins) == 0 {
				return true // allow all when not configured (dev)
			}
			origin := r.Header.Get("Origin")
			// The origin check exists to stop a web page on another site from opening a
			// gateway connection with a signed-in user's ambient credentials. A client
			// that sends no Origin is not a browser (a bot, a native app): it holds its
			// token explicitly, so there is nothing for the check to protect - browsers
			// always send Origin on a WebSocket handshake.
			if origin == "" || weborigin.IsDesktop(origin) {
				return true
			}
			for _, o := range cfg.AllowedOrigins {
				if o == origin {
					return true
				}
			}
			return false
		},
	}
	if upgrader.ReadBufferSize == 0 {
		upgrader.ReadBufferSize = 4096
	}
	if upgrader.WriteBufferSize == 0 {
		upgrader.WriteBufferSize = 4096
	}

	return &Server{
		hub:             cfg.Hub,
		resolve:         cfg.Resolver,
		readyData:       cfg.ReadyDataProvider,
		upgrade:         upgrader,
		recheckInterval: 30 * time.Second,
		recheckTimeout:  5 * time.Second,
		recheckRooms:    cfg.RecheckRooms,
		botConn:         cfg.BotConnection,
	}
}

// ServeHTTP handles GET /events and upgrades to WebSocket.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/events" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	epoch, ready := s.hub.admissionEpoch()
	if !ready {
		w.Header().Set("Retry-After", "2")
		s.writeError(w, r, http.StatusServiceUnavailable, "event stream unavailable")
		return
	}

	scheme, token := extractToken(r)
	if token == "" {
		s.writeError(w, r, 401, "missing or invalid authorization")
		return
	}

	raw, err := hex.DecodeString(token)
	if err != nil || len(raw) == 0 {
		s.writeError(w, r, 401, "invalid token format")
		return
	}

	hash := sha256.Sum256(raw)
	tokenHash := hex.EncodeToString(hash[:])

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	var user *auth.User
	var sessionID int64
	if scheme == "Bot" {
		// A bot has no session row: its identity is the application's token, hashed
		// the same way. sessionID stays 0 - nothing keys on it for bots.
		br, ok := s.resolve.(BotResolver)
		if !ok {
			s.writeError(w, r, 401, "bot tokens are not enabled")
			return
		}
		user, err = br.ResolveBot(ctx, tokenHash)
		if err != nil {
			logger.Err("stargate", err, map[string]any{"path": "/events", "scheme": "bot"})
			s.writeError(w, r, 500, "internal error")
			return
		}
		if user == nil {
			s.writeError(w, r, 401, "invalid bot token")
			return
		}
	} else {
		var session *auth.Session
		user, session, err = s.resolve.Resolve(ctx, tokenHash)
		if err != nil {
			logger.Err("stargate", err, map[string]any{"path": "/events"})
			s.writeError(w, r, 500, "internal error")
			return
		}
		if user == nil || session == nil {
			s.writeError(w, r, 401, "invalid or expired session")
			return
		}
		sessionID = session.SessionID
	}

	// Every socket costs a READY assembly and a fan-out slot; a person has a few devices
	// and tabs, not hundreds, and nothing else keeps one account from opening thousands.
	ok, counted := s.hub.acquireConn(ctx, user.ID)
	if !ok {
		s.writeError(w, r, 429, "too many connections for this account")
		return
	}

	conn, err := s.upgrade.Upgrade(w, r, nil)
	if err != nil {
		if counted {
			s.hub.releaseConn(user.ID)
		}
		logger.Warn("stargate", "upgrade failed: %v", err)
		return
	}

	client := newClient(s.hub, conn, user.ID, sessionID)
	client.idle.idle = r.URL.Query().Get("idle") == "1"
	client.slotCounted = counted
	client.bot = user.Bot
	client.holdUntilReady()
	if !s.hub.registerAtEpoch(client, &epoch) {
		_ = conn.Close()
		if counted {
			s.hub.releaseConn(user.ID)
		}
		return
	}

	// Auto-subscribe to own user stream for relationship requests, PMs, etc.
	client.join("user", strconv.FormatInt(user.ID, 10))

	readyUser := map[string]interface{}{
		"id":           id.Format(user.ID),
		"username":     user.Username,
		"display_name": user.DisplayName,
		"public_flags": auth.PublicFlags(user),
		"bot":          user.Bot,
		// Both are the client's half of a space's verification level: whether the address
		// is confirmed, and how old the account is. Without them the composer can only
		// learn it is blocked by being refused a message it already let someone write.
		"verified_email": user.VerifiedEmail,
		"created_at":     user.CreatedAt,
	}
	if user.Avatar != "" {
		readyUser["avatar"] = user.Avatar
	}
	if user.Banner != "" {
		readyUser["banner"] = user.Banner
	}
	if user.AboutMe != "" {
		readyUser["about_me"] = user.AboutMe
	}
	if user.Bio != "" {
		readyUser["bio"] = user.Bio
	}
	readyUser["pronouns"] = user.Pronouns
	readyUser["birthday_opt_in"] = user.BirthdayOptIn
	readyUser["underage"] = user.Underage()
	readyUser["block_bot_pms"] = user.BlockBotPMs
	if b := auth.BirthdayMMDD(user); b != "" {
		readyUser["birthday"] = b
	}
	if p := connectedSelfPresence(r.Context(), user); p.Status != "" || p.CustomStatus != "" {
		readyUser["presence"] = p
	}
	readyPayload := ReadyPayload{
		AutomaticIdle: s.hub.idle != nil && s.hub.nodes != nil,
		User:          readyUser,
		SessionID:     strconv.FormatInt(sessionID, 10),
		Region:        s.hub.region,
	}
	var channelIDs []string
	var channelScopes map[string]Scope
	if s.readyData != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		data, err := s.readyData.GetReadyData(ctx, user.ID)
		cancel()
		if err != nil {
			// No partial/empty READY on an authority failure. The socket was registered
			// to hold user events while loading, but its pumps have not started: release
			// it here so reconnect can retry from authoritative state.
			logger.Err("stargate", err, map[string]any{"stage": "ready_data", "user_id": user.ID})
			_ = conn.Close()
			s.hub.unregister(client)
			return
		}
		if err == nil && data != nil {
			readyPayload.Rooms = data.Rooms
			readyPayload.Relationships = data.Relationships
			readyPayload.Spaces = data.Spaces
			readyPayload.SpaceRooms = data.SpaceRooms
			readyPayload.VoiceStates = data.VoiceStates
			readyPayload.Calls = data.Calls
			if user.Bot {
				readyPayload.Bridges = data.Bridges
			}
			channelIDs = data.ChannelIDs
			channelScopes = data.ChannelScopes
		}
	}
	// Enqueue OpReady before subscribing to space/room channels so a burst of live events
	// cannot fill c.send ahead of OpReady and cause OpReady to be dropped.
	client.sendReady(readyPayload)
	for _, cid := range channelIDs {
		if client.join("space", cid) {
			if sc, ok := channelScopes[cid]; ok {
				client.recordScope(cid, sc)
			}
		}
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	safego.Go("stargate", func() { s.revalidateConnection(ctx2, client, scheme, tokenHash) })
	safego.Go("stargate", func() { client.writePump(ctx2) })
	if user.Bot && s.botConn != nil {
		s.botConn(user.ID, "")
		client.onEnd = func(how string) { s.botConn(user.ID, how) }
	}
	client.readPump(ctx2)
}

// How a connection ended, as BotConnection is told.
const (
	EndClosed = "closed" // the client said goodbye
	EndLost   = "lost"   // it went without a word
	EndServer = "server" // this side closed it
)

func (c *Client) howEnded(err error) string {
	var bye *websocket.CloseError
	switch {
	case c.hungUp.Load():
		return EndServer
	case errors.As(err, &bye) && bye.Code != websocket.CloseAbnormalClosure:
		return EndClosed
	}
	return EndLost
}

// maxConnectionsPerUser caps one account's simultaneous sockets, on every gateway together
// when they share a node registry.
const maxConnectionsPerUser = 25

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]interface{}{
		"op": OpError,
		"d":  ErrorPayload{Code: status, Message: msg},
	})
	_, _ = w.Write(body)
}

// extractToken returns the credential and its scheme: "Bearer" for a session token (from
// the Authorization header, the session_token cookie, or ?token= for browsers, which
// cannot set headers on a WebSocket) or "Bot" for a bot token, which is accepted from the
// Authorization header only - a bot can set headers, and a token in a URL leaks.
func extractToken(r *http.Request) (scheme, token string) {
	if h := r.Header.Get("Authorization"); h != "" {
		if prefix := "Bearer "; strings.HasPrefix(h, prefix) {
			return "Bearer", strings.TrimSpace(strings.TrimPrefix(h, prefix))
		}
		if prefix := "Bot "; strings.HasPrefix(h, prefix) {
			return "Bot", strings.TrimSpace(strings.TrimPrefix(h, prefix))
		}
	}
	if c, _ := r.Cookie("session_token"); c != nil && c.Value != "" {
		return "Bearer", c.Value
	}
	return "Bearer", r.URL.Query().Get("token")
}
