package webhooks

import (
	"context"
	"sort"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Moderating bridged people: a moderator (Kick Members, or Manage Messages in the room) blocks
// a puppet from its bridge, which refuses that person's future sends, edits and reactions
// through it and tells the driver (BRIDGE_PUPPET_BLOCK) so it can tell the other side. A block
// is kept by the external user id, so it outlives the puppet being forgotten. Moderators act
// on puppet ids only: the external user id is never shown to them.

// blocksPage is how many blocks one GET returns.
const blocksPage = 50

// moderatedBridge loads a bridge whose puppets the actor may moderate.
func (s *Service) moderatedBridge(ctx context.Context, actor *auth.User, bridgeID int64) (*Webhook, error) {
	if err := s.bridgesReady(); err != nil {
		return nil, err
	}
	b, room, err := s.loadBridge(ctx, bridgeID)
	if err != nil {
		return nil, err
	}
	p, err := s.perms(ctx, actor.ID, room)
	if err != nil {
		return nil, err
	}
	if !permissions.Has(p, permissions.PermViewRoom) {
		return nil, ErrUnknownBridge
	}
	if !permissions.Has(p, permissions.PermKickMembers) && !permissions.Has(p, permissions.PermManageMessages) {
		return nil, &PermissionError{Permission: "MANAGE_MESSAGES"}
	}
	return b, nil
}

// BlockPuppet blocks a bridged person (by puppet id) from the bridge.
func (s *Service) BlockPuppet(ctx context.Context, actor *auth.User, bridgeID, puppetID int64, reason string) error {
	b, err := s.moderatedBridge(ctx, actor, bridgeID)
	if err != nil {
		return err
	}
	p, err := s.store.GetPuppetByID(ctx, puppetID)
	if err != nil {
		return err
	}
	if p == nil || p.BridgeID != b.ID {
		return ErrUnknownPuppet
	}
	if existing, err := s.store.GetBlock(ctx, b.ID, p.ExternalUserID); err != nil {
		return err
	} else if existing != nil {
		return nil
	}
	if r := []rune(reason); len(r) > 512 {
		reason = string(r[:512])
	}
	if err := s.store.PutBlock(ctx, &Block{
		BridgeID: b.ID, ExternalUserID: p.ExternalUserID, PuppetID: p.PuppetID, Name: p.Name,
		BlockedAt: s.now(), BlockedBy: actor.ID, Reason: reason,
	}); err != nil {
		return err
	}
	s.spaces.RecordAudit(ctx, b.SpaceID, actor.ID, spaces.AuditBridgePuppetBlock, id.Format(p.PuppetID),
		map[string]spaces.AuditChange{"name": {New: p.Name}, "bridge_id": {New: id.Format(b.ID)}}, reason)
	s.publishDriver(ctx, b, "BRIDGE_PUPPET_BLOCK", map[string]interface{}{
		"bridge_id": id.Format(b.ID), "puppet_id": id.Format(p.PuppetID), "external_user_id": p.ExternalUserID,
	})
	return nil
}

// UnblockPuppet lifts a block (the puppet may have been forgotten since: the block list has
// its id).
func (s *Service) UnblockPuppet(ctx context.Context, actor *auth.User, bridgeID, puppetID int64, reason string) error {
	b, err := s.moderatedBridge(ctx, actor, bridgeID)
	if err != nil {
		return err
	}
	list, err := s.store.ListBlocks(ctx, b.ID, maxBlocksListed)
	if err != nil {
		return err
	}
	var found *Block
	for i := range list {
		if list[i].PuppetID == puppetID {
			found = &list[i]
			break
		}
	}
	if found == nil {
		return ErrUnknownPuppet
	}
	if err := s.store.DeleteBlock(ctx, b.ID, found.ExternalUserID); err != nil {
		return err
	}
	s.spaces.RecordAudit(ctx, b.SpaceID, actor.ID, spaces.AuditBridgePuppetUnblock, id.Format(puppetID),
		map[string]spaces.AuditChange{"name": {Old: found.Name}, "bridge_id": {New: id.Format(b.ID)}}, reason)
	s.publishDriver(ctx, b, "BRIDGE_PUPPET_UNBLOCK", map[string]interface{}{
		"bridge_id": id.Format(b.ID), "puppet_id": id.Format(puppetID), "external_user_id": found.ExternalUserID,
	})
	return nil
}

// ListBlocks is a bridge's blocks, newest first, a page at a time (before: a puppet id from the
// previous page).
func (s *Service) ListBlocks(ctx context.Context, actor *auth.User, bridgeID int64, before int64) ([]map[string]interface{}, error) {
	b, err := s.moderatedBridge(ctx, actor, bridgeID)
	if err != nil {
		return nil, err
	}
	list, err := s.store.ListBlocks(ctx, b.ID, maxBlocksListed)
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].BlockedAt.Equal(list[j].BlockedAt) {
			return list[i].BlockedAt.After(list[j].BlockedAt)
		}
		return list[i].PuppetID > list[j].PuppetID
	})
	if before != 0 {
		for i := range list {
			if list[i].PuppetID == before {
				list = list[i+1:]
				break
			}
		}
	}
	if len(list) > blocksPage {
		list = list[:blocksPage]
	}
	out := make([]map[string]interface{}, 0, len(list))
	for i := range list {
		out = append(out, s.blockJSON(ctx, &list[i]))
	}
	return out, nil
}
