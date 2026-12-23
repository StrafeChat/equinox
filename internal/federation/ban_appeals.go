package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// Ban appeals across instances. The person's home asks the space's origin, signed, for that
// person alone. Neither route requires the asker to be a peer of the space: banning the last
// member an instance had in it ends that, and they are who appeals.

// SpaceOwnBanRequest: POST /spaces/bans/own, and POST /spaces/bans/appeal with Text set.
type SpaceOwnBanRequest struct {
	Space SpaceRef `json:"space"`
	User  string   `json:"user"`
	Text  string   `json:"text,omitempty"`
}

func (s *Service) askOwnBan(ctx context.Context, origin, path string, originSpaceID int64, user *auth.User, text string) (*spaces.OwnBan, error) {
	req := SpaceOwnBanRequest{Space: SpaceRef{OriginDomain: origin, OriginSpaceID: id.Format(originSpaceID)}, User: s.FIDOf(user), Text: text}
	var reply spaces.OwnBan
	if _, err := s.client.Do(ctx, origin, http.MethodPost, path, req, &reply); err != nil {
		// These routes never answer 404 themselves: the origin predates them.
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return nil, spaces.ErrAppealUnsupported
		}
		return nil, spaceOriginError(err, origin, path)
	}
	return &reply, nil
}

func (s *Service) RemoteOwnBan(ctx context.Context, origin string, originSpaceID int64, user *auth.User) (*spaces.OwnBan, error) {
	return s.askOwnBan(ctx, origin, "/spaces/bans/own", originSpaceID, user, "")
}

func (s *Service) RemoteAppealBan(ctx context.Context, origin string, originSpaceID int64, user *auth.User, text string) (*spaces.OwnBan, error) {
	return s.askOwnBan(ctx, origin, "/spaces/bans/appeal", originSpaceID, user, text)
}

// ownBanRequest reads either request: the space hosted here and the asker's own user.
func (h *Handler) ownBanRequest(c fiber.Ctx) (body SpaceOwnBanRequest, spaceID int64, user *auth.User, err error) {
	if err = json.Unmarshal(c.Body(), &body); err != nil {
		return body, 0, nil, ErrInvalidFID
	}
	if !h.svc.IsLocalServer(body.Space.OriginDomain) {
		return body, 0, nil, errNotSpaceOrigin
	}
	if spaceID, err = id.Parse(body.Space.OriginSpaceID); err != nil {
		return body, 0, nil, ErrInvalidFID
	}
	user, err = h.spaceActor(c, body.User)
	return body, spaceID, user, err
}

// SpaceOwnBan POST /spaces/bans/own - whether a peer's user is banned from a space here.
func (h *Handler) SpaceOwnBan(c fiber.Ctx) error {
	_, spaceID, user, err := h.ownBanRequest(c)
	if errors.Is(err, ErrRemoteUserNotFound) {
		return c.JSON(spaces.OwnBan{}) // never seen here, so never banned here
	}
	if err != nil {
		return spaceFail(c, err, nil)
	}
	ban, err := h.svc.spaceSvc.OwnBan(c.Context(), user.ID, spaceID)
	if err != nil {
		return spaceFail(c, err, map[string]any{"space_id": spaceID})
	}
	return c.JSON(ban)
}

// SpaceBanAppeal POST /spaces/bans/appeal - a peer's user appeals their ban.
func (h *Handler) SpaceBanAppeal(c fiber.Ctx) error {
	body, spaceID, user, err := h.ownBanRequest(c)
	if errors.Is(err, ErrRemoteUserNotFound) {
		err = spaces.ErrNotBanned
	}
	if err != nil {
		return spaceFail(c, err, nil)
	}
	ban, err := h.svc.spaceSvc.AppealBan(c.Context(), user.ID, spaceID, body.Text)
	if err != nil {
		return spaceFail(c, err, map[string]any{"space_id": spaceID})
	}
	return c.JSON(ban)
}
