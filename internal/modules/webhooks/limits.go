package webhooks

import "context"

// Incoming webhooks, bridges and follows share room and space limits. Moves
// take a room slot only. Uploads, audit entries and events stay outside the lease.
func (s *Service) placeWebhook(ctx context.Context, wh *Webhook, from int64, cols ...string) error {
	return s.repo.WithWebhookWrite(ctx, wh.SpaceID, func(ctx context.Context, slots []webhookSlot) error {
		var inRoom, bridges, roomBridges int
		for _, slot := range slots {
			if slot.kind == TypeBridge {
				bridges++
			}
			if slot.roomID == wh.RoomID {
				inRoom++
				if slot.kind == TypeBridge {
					roomBridges++
				}
			}
		}
		if from != 0 && !occupies(slots, wh.ID, from) {
			return ErrUnknownWebhook
		}
		if wh.Type == TypeBridge && roomBridges >= s.cfg.BridgesPerRoom {
			return &BridgeLimitError{Max: s.cfg.BridgesPerRoom, Scope: "room"}
		}
		if inRoom >= s.cfg.PerRoom {
			return &LimitError{Max: s.cfg.PerRoom, Scope: "room"}
		}
		if from != 0 {
			return s.repo.Move(ctx, wh, from, cols...)
		}
		if wh.Type == TypeBridge && bridges >= s.cfg.BridgesPerSpace {
			return &BridgeLimitError{Max: s.cfg.BridgesPerSpace, Scope: "space"}
		}
		if len(slots) >= s.cfg.PerSpace {
			return &LimitError{Max: s.cfg.PerSpace, Scope: "space"}
		}
		return s.repo.Create(ctx, wh)
	})
}

// A stale move or deletion must not leave an index entry in a new room
// or modify a webhook outside the room in which permission was checked.
func occupies(slots []webhookSlot, id, roomID int64) bool {
	for _, slot := range slots {
		if slot.id == id {
			return slot.roomID == roomID
		}
	}
	return false
}

func (s *Service) deleteWebhook(ctx context.Context, wh *Webhook) error {
	return s.repo.WithWebhookWrite(ctx, wh.SpaceID, func(ctx context.Context, slots []webhookSlot) error {
		if !occupies(slots, wh.ID, wh.RoomID) {
			return ErrUnknownWebhook
		}
		return s.repo.Delete(ctx, wh)
	})
}

// Skip an unnecessary upload when the destination is already full.
// Only placeWebhook can admit the write after the upload finishes.
func (s *Service) checkUploadCapacity(ctx context.Context, spaceID, roomID int64, moving bool) error {
	if n, err := s.repo.CountByRoom(ctx, roomID); err != nil {
		return err
	} else if n >= s.cfg.PerRoom {
		return &LimitError{Max: s.cfg.PerRoom, Scope: "room"}
	}
	if !moving {
		if n, err := s.repo.CountBySpace(ctx, spaceID); err != nil {
			return err
		} else if n >= s.cfg.PerSpace {
			return &LimitError{Max: s.cfg.PerSpace, Scope: "space"}
		}
	}
	return nil
}
