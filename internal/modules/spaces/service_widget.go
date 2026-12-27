package spaces

import "context"

// WidgetInfo is the public widget document for a space: enough to render a "join us"
// card outside Strafe. Nothing member-identifying is included.
type WidgetInfo struct {
	ID            int64
	Name          string
	Icon          string
	Description   string
	MemberCount   int
	PresenceCount int
	// InviteCode is empty when no widget room is configured.
	InviteCode string
	RoomName   string
}

// Widget builds the public widget document. ErrSpaceNotFound when the space doesn't
// exist or its widget is disabled - a disabled widget must look identical to a missing
// space to an outsider.
func (s *Service) Widget(ctx context.Context, spaceID int64) (*WidgetInfo, error) {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil || !sp.WidgetEnabled {
		return nil, ErrSpaceNotFound
	}
	counts, err := s.previewCounts(ctx, spaceID, true)
	if err != nil {
		return nil, err
	}
	info := &WidgetInfo{
		ID:            sp.ID,
		Name:          sp.Name,
		Icon:          sp.Icon,
		Description:   sp.Description,
		MemberCount:   counts.Members,
		PresenceCount: counts.Online,
	}
	if sp.WidgetRoomID != nil {
		if room, err := s.roomRepo.GetByID(ctx, *sp.WidgetRoomID); err == nil && room != nil {
			info.RoomName = room.Name
		}
		// Only the origin admits anyone. An invite minted here would add a member the origin
		// knows nothing about, past its bans.
		if s.mirrorOrigin(ctx, sp.ID) == "" {
			code, err := s.ensureWidgetInvite(ctx, sp)
			if err != nil {
				return nil, err
			}
			info.InviteCode = code
		}
	}
	return info, nil
}

// ensureWidgetInvite returns the space's widget invite, minting a permanent one (in the
// owner's name) when there isn't a live one yet.
func (s *Service) ensureWidgetInvite(ctx context.Context, sp *Space) (string, error) {
	if sp.WidgetInviteCode != "" {
		inv, err := s.repo.GetInviteByCode(ctx, sp.WidgetInviteCode)
		if err != nil {
			return "", err
		}
		if inv != nil && inv.SpaceID == sp.ID {
			return inv.Code, nil
		}
	}
	inv, err := s.mintInvite(ctx, sp.ID, sp.OwnerID, nil)
	if err != nil {
		return "", err
	}
	if err := s.repo.UpdateSpaceFields(ctx, sp.ID, map[string]interface{}{"widget_invite_code": inv.Code}); err != nil {
		return "", err
	}
	sp.WidgetInviteCode = inv.Code
	return inv.Code, nil
}
