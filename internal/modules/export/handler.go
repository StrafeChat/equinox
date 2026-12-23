package export

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

const (
	// stallLimit is how long a reader may take nothing before the download is given up.
	stallLimit = time.Minute
	// longest is the most one archive may take, whatever its size and the reader's speed.
	longest = 2 * time.Hour
)

// Handler is the HTTP side.
type Handler struct {
	svc *Service
	// instance is what the archive calls this server.
	instance string
}

func NewHandler(svc *Service, instance string) *Handler {
	return &Handler{svc: svc, instance: instance}
}

// caller is the session's person, or nil after writing the refusal. A bot has no export: what
// it owns is its application's owner's.
func caller(c fiber.Ctx) (*auth.User, *auth.Session, error) {
	c.Set("Cache-Control", "no-store")
	u, sess := auth.GetUser(c), auth.GetSession(c)
	if u == nil {
		return nil, nil, c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if sess == nil || u.Bot || u.System || u.IsRemote() {
		return nil, nil, c.Status(http.StatusForbidden).JSON(fiber.Map{"error": auth.ErrSessionRequired.Error(), "code": "session_required"})
	}
	return u, sess, nil
}

func fail(c fiber.Ctx, err error) error {
	if status, code := auth.StepUpErrorStatus(err); status != 0 {
		return c.Status(status).JSON(fiber.Map{"error": err.Error(), "code": code})
	}
	logger.Err("export", err, map[string]any{"method": c.Method()})
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// Create POST /users/@me/export: re-authenticates and answers with a one-time download path.
func (h *Handler) Create(c fiber.Ctx) error {
	u, sess, done := caller(c)
	if u == nil {
		return done
	}
	var in Input
	if json.Unmarshal(c.Body(), &in) != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	token, expires, err := h.svc.Request(c.Context(), u, sess, in)
	if err != nil {
		return fail(c, err)
	}
	return c.Status(http.StatusCreated).JSON(fiber.Map{"download": "/exports/" + token, "expires_at": expires})
}

// Download GET /exports/:ticket: the archive. The ticket is the whole of the authorization, as
// a browser saving a file sends no headers of ours; it is gone from the first request on.
func (h *Handler) Download(c fiber.Ctx) error {
	c.Set("Cache-Control", "no-store")
	// Something looking the link over first must not use it up.
	if c.Method() != http.MethodGet {
		return c.SendStatus(http.StatusMethodNotAllowed)
	}
	u, t, release, err := h.svc.Redeem(c.Context(), c.Params("ticket"))
	switch {
	case errors.Is(err, ErrTicket):
		return c.Status(http.StatusGone).SendString(err.Error())
	case errors.Is(err, ErrBusy):
		c.Set("Retry-After", "60")
		return c.Status(http.StatusServiceUnavailable).SendString(err.Error())
	case err != nil:
		return fail(c, err)
	}
	c.Set("Content-Type", "application/zip")
	c.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="strafechat-%s-%s.zip"`, fileWord(u.Username), h.svc.now().UTC().Format("2006-01-02")))
	conn := c.RequestCtx().Conn()
	return c.SendStreamWriter(func(w *bufio.Writer) {
		// The request's context ends with the handler; the archive outlives it.
		ctx, cancel := context.WithTimeout(context.Background(), longest)
		defer cancel()
		defer release()
		started := time.Now()
		// Outside the middleware that catches panics, on a goroutine of the server's own.
		defer func() {
			if r := recover(); r != nil {
				logger.Err("export", fmt.Errorf("panic: %v", r), map[string]any{"user_id": u.ID})
			}
		}()
		if err := h.svc.Write(ctx, &patient{w, conn}, w.Flush, h.instance, u, t.Files); err != nil {
			// Most often a download the person stopped. The file ends without a zip's
			// directory, so no program takes it for a whole one.
			logger.Info("export", "unfinished user_id=%d after=%s: %v", u.ID, time.Since(started).Round(time.Second), err)
			return
		}
		logger.Info("export", "done user_id=%d took=%s", u.ID, time.Since(started).Round(time.Millisecond))
	})
}

// patient writes with the connection's deadline moved on before each write. The server sets
// one deadline for a whole response, which a large archive would run into; this way it only
// passes when the reader stops taking anything.
type patient struct {
	w    *bufio.Writer
	conn net.Conn
}

func (p *patient) Write(b []byte) (int, error) {
	if p.conn != nil {
		_ = p.conn.SetWriteDeadline(time.Now().Add(stallLimit))
	}
	return p.w.Write(b)
}

// fileWord keeps the characters of a username that are plain in a header and a file name.
func fileWord(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, s)
}

// ListRooms GET /users/@me/export/rooms: where the person may have written, for the encrypted
// export their device makes.
func (h *Handler) ListRooms(c fiber.Ctx) error {
	u, _, done := caller(c)
	if u == nil {
		return done
	}
	list, err := h.svc.Rooms(c.Context(), u)
	if err != nil {
		return fail(c, err)
	}
	if list == nil {
		list = []*Place{}
	}
	return c.JSON(fiber.Map{"rooms": list})
}

// ListEncrypted GET /users/@me/export/encrypted?rooms=&before=: a page of the person's own
// encrypted messages in those rooms.
func (h *Handler) ListEncrypted(c fiber.Ctx) error {
	u, _, done := caller(c)
	if u == nil {
		return done
	}
	bad := func(what string) error {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": what, "code": "invalid_body"})
	}
	var ids []int64
	for _, raw := range strings.Split(c.Query("rooms"), ",") {
		roomID, err := id.Parse(raw)
		if err != nil {
			return bad("rooms must be room ids separated by commas")
		}
		ids = append(ids, roomID)
	}
	if len(ids) > MaxEncryptedRooms {
		return bad(fmt.Sprintf("at most %d rooms at a time", MaxEncryptedRooms))
	}
	var before int64
	if raw := c.Query("before"); raw != "" && raw != "0" {
		var err error
		if before, err = id.Parse(raw); err != nil {
			return bad("invalid before")
		}
	}
	page, next, err := h.svc.Encrypted(c.Context(), u.ID, ids, before)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(fiber.Map{"items": page, "next": next})
}
