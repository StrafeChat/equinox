package stargate

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// Presence across regions.
//
// The node registry (nodes.go) lives in one region's Redis, so "the last gateway let this
// user go" is only ever true of that region, while the online flag it leads to is shared by
// all of them. Someone who changes region, or has a device in each, would be written offline
// by the region they left while connected to another - and stay so, since the region holding
// them saw them arrive long ago and a chosen status never touches the flag. Two things
// prevent it:
//
//   - Before writing offline, a region asks the connection leases every region shares.
//   - A region told by another that a user it holds is offline says they are online again.
//     That covers a lease that could not be read or had lapsed.

// presenceSettle is sent over the event bus by a region that let go of a user another one
// still holds: the holder announces them again, since what the region that let go knew
// (their game, say) no longer counts. Never delivered to a client.
const presenceSettle = "PRESENCE_SETTLE"

// connectionLeases answers from the connection leases all regions share.
type connectionLeases interface {
	HeldElsewhere(ctx context.Context, userID int64, nodeID string) (bool, error)
}

// SetConnectionLeases makes offline span regions. Without it the registry's word is final,
// which is right when there is one region.
func (p *DefaultPresenceNotifier) SetConnectionLeases(l *cluster.ScyllaConnCap) {
	if l != nil {
		p.leases = l
	}
}

// heldElsewhere reports whether another gateway has a live connection of the user's. A
// failed check reads as no: a region that does hold them puts them back online.
func (p *DefaultPresenceNotifier) heldElsewhere(ctx context.Context, userID int64) bool {
	if p.leases == nil || p.nodes == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, authzTimeout)
	defer cancel()
	held, err := p.leases.HeldElsewhere(ctx, userID, p.nodes.Node())
	if err != nil {
		logger.Warn("stargate", "could not check other regions before going offline: user_id=%d: %v", userID, err)
		return false
	}
	return held
}

// leftHere is a user no gateway of this region holds, but one of another region does. A
// lease whose release failed looks the same until it lapses, so it is checked once more
// after that: by then only a real connection still has one, and its own end writes offline.
func (p *DefaultPresenceNotifier) leftHere(ctx context.Context, userID int64) {
	if p.settle != nil {
		p.settle(ctx, userID)
	}
	time.AfterFunc(p.leaseRecheck, func() {
		safego.Run("stargate", func() {
			ctx := context.Background()
			if on, err := p.nodes.Online(ctx, userID); err != nil || on || p.heldElsewhere(ctx, userID) {
				return
			}
			if p.readsOffline(ctx, userID) {
				return
			}
			p.writeOffline(ctx, userID)
		})
	})
}

func (p *DefaultPresenceNotifier) publishSettle(ctx context.Context, userID int64) {
	bus := cluster.ScyllaEventBusAuthority()
	if bus == nil {
		return
	}
	uid := id.Format(userID)
	raw, err := json.Marshal(RedisEnvelope{Type: presenceSettle, UserID: uid, Region: p.region})
	if err != nil {
		return
	}
	if err := bus.Send(ctx, redisChannel("user", uid), raw, p.region); err != nil {
		logger.Warn("stargate", "presence settle not sent: user_id=%d: %v", userID, err)
	}
}

// forgetCached drops this region's cached copy of a user another region changed, and once
// more shortly after: a read that began before the change reached this region's database
// could otherwise put the old copy back for as long as the cache keeps it.
func (p *DefaultPresenceNotifier) forgetCached(userID int64) {
	c, ok := p.userRepo.(interface {
		InvalidateUser(context.Context, int64, string)
	})
	if !ok {
		return
	}
	c.InvalidateUser(context.Background(), userID, "")
	time.AfterFunc(2*time.Second, func() { c.InvalidateUser(context.Background(), userID, "") })
}

// remotePresence looks at an event from another region before it is delivered, and reports
// whether it is used up: a settle is never for clients, and neither is another region's
// word that a user connected here is offline.
func (h *Hub) remotePresence(msg *redis.Message) bool {
	if !strings.HasPrefix(msg.Channel, redisPrefix+":user:") {
		return false
	}
	if !strings.Contains(msg.Payload, presenceUpdateEvent) && !strings.Contains(msg.Payload, presenceSettle) {
		return false
	}
	var env struct {
		Type   string `json:"t"`
		UserID string `json:"user_id"`
		From   int64  `json:"from"`
		Data   struct {
			UserID   string `json:"user_id"`
			Presence struct {
				Status string `json:"status"`
			} `json:"presence"`
		} `json:"d"`
	}
	if json.Unmarshal([]byte(msg.Payload), &env) != nil || env.From != 0 {
		return false
	}
	userID, err := strconv.ParseInt(env.UserID, 10, 64)
	if err != nil {
		return false
	}
	switch env.Type {
	case presenceSettle:
		if n, ok := h.presenceNotify.(ActivityNotifier); ok && h.holds(userID) {
			safego.Go("stargate", func() { n.ActivityChanged(context.Background(), userID) })
		}
		return true
	case presenceUpdateEvent:
		// The copy on a user's own channel naming them is their own view of themselves:
		// one per change, whoever else is told. The rest are friends' presences.
		if env.Data.UserID != env.UserID {
			return false
		}
		if n, ok := h.presenceNotify.(interface{ forgetCached(int64) }); ok {
			n.forgetCached(userID)
		}
		if env.Data.Presence.Status != "offline" || !h.holds(userID) {
			return false
		}
		n, ok := h.presenceNotify.(interface{ MarkOnline(context.Context, int64) })
		if !ok {
			return false
		}
		logger.Info("stargate", "another region marked a user connected here offline; correcting: user_id=%d", userID)
		safego.Go("stargate", func() { n.MarkOnline(context.Background(), userID) })
		return true
	}
	return false
}

// holds reports whether the user is present on this gateway, the grace after their last
// socket included.
func (h *Hub) holds(userID int64) bool {
	h.regMu.RLock()
	defer h.regMu.RUnlock()
	_, pending := h.pendingOffline[userID]
	return pending || h.hasAnyClientLocked(userID)
}
