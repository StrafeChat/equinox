package stargate

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"

	"github.com/StrafeChat/equinox/internal/safego"
	"golang.org/x/sync/errgroup"
)

var errRoomAccessRefused = errors.New("held channel access refused")
var errRoomCheckPanicked = errors.New("held channel check panicked")

// connectionChannelsValid reuses the subscription authorizer, including space-wide
// channels, PM membership and private-thread rules. It never infers access from cached
// scope data. The caller's deadline covers queueing and every check, not each channel
// separately. An inconclusive pass must reconnect rather than retain stale access.
func (h *Hub) connectionChannelsValid(ctx context.Context, c *Client) (bool, error) {
	since := h.grantSeq.Load()
	var ids []string
	for _, key := range c.listSubs() {
		typ, id, ok := strings.Cut(key, ":")
		if ok && typ == "space" {
			ids = append(ids, id)
		}
	}
	group, workCtx := errgroup.WithContext(ctx)
	var next atomic.Int64
	for range min(4, len(ids)) {
		group.Go(func() error {
			err := errRoomCheckPanicked
			safego.Run("stargate", func() { err = h.checkHeldChannels(workCtx, c, ids, &next, since) })
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Hub) checkHeldChannels(ctx context.Context, c *Client, ids []string, next *atomic.Int64, since uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		index := int(next.Add(1) - 1)
		if index >= len(ids) {
			return nil
		}
		id := ids[index]
		if !c.heldBeforeGrant(id, since) {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case h.roomRecheckSlots <- struct{}{}:
		}
		allowed, scope, err := func() (bool, *Scope, error) {
			defer func() { <-h.roomRecheckSlots }()
			return h.checkSubscribeScope(ctx, c.userID, "space", id)
		}()
		// An unsubscribe or a newer authoritative grant overtook this read. Like the
		// existing grant worker, this pass must not revoke from a pre-grant snapshot.
		if !c.heldBeforeGrant(id, since) {
			continue
		}
		if err != nil {
			return err
		}
		if !allowed {
			return errRoomAccessRefused
		}
		c.settleGrant(id, since, scope)
	}
}

func (c *Client) heldBeforeGrant(id string, since uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.gone {
		return false
	}
	_, held := c.subs[c.subKey("space", id)]
	return held && c.granted[id] <= since
}
