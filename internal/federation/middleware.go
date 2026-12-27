package federation

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/logger"
)

const localsKeyDomain = "federation_domain"

// RequesterDomain is the verified peer domain of an inbound federation request.
func RequesterDomain(c fiber.Ctx) string {
	v, _ := c.Locals(localsKeyDomain).(string)
	return v
}

// Federation control requests do not need the attachment-sized HTTP limit.
// Use the registered route so query strings and path parameters cannot change
// the allowance. Message and device relays retain their own payload limits.
const maxControlBody = 4 << 20

func isMessageRelay(path string) bool {
	switch path {
	case BasePath + "/rooms/messages", BasePath + "/spaces/messages", BasePath + "/announcements/deliver", BasePath + "/to_device":
		return true
	}
	return false
}

// RequireInstance verifies the request signature (see signing.go), the peer policy, the
// timestamp window and nonce uniqueness, then records the peer domain in Locals.
func (s *Service) RequireInstance() fiber.Handler {
	return func(c fiber.Ctx) error {
		domain := strings.ToLower(strings.TrimSpace(c.Get(HeaderInstance)))
		ts := strings.TrimSpace(c.Get(HeaderTimestamp))
		nonce := strings.TrimSpace(c.Get(HeaderNonce))
		sigHeader := strings.TrimSpace(c.Get(HeaderSignature))
		if domain == "" || ts == "" || nonce == "" || sigHeader == "" {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "missing federation signature headers"})
		}
		if len(nonce) > 128 || !ValidPeerDomain(s.fcfg, domain) || !s.fcfg.IsAllowedPeer(domain) {
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "instance not allowed"})
		}
		tsInt, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "bad timestamp"})
		}
		if skew := time.Now().Unix() - tsInt; skew > MaxClockSkewSeconds || skew < -MaxClockSkewSeconds {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "request timestamp out of range"})
		}
		eq := strings.IndexByte(sigHeader, '=')
		if eq <= 0 {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "bad signature header"})
		}
		// Reject malformed signatures before hashing the body or contacting a peer.
		keyID, sig := sigHeader[:eq], decodeSignature(sigHeader[eq+1:])
		if sig == nil {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "bad signature header"})
		}

		fedPath := strings.TrimPrefix(c.Path(), BasePath)
		if fedPath == "" {
			fedPath = "/"
		}
		if q := c.Request().URI().QueryString(); len(q) > 0 {
			fedPath += "?" + string(q)
		}
		if !isMessageRelay(c.Route().Path) {
			if len(c.BodyRaw()) > maxControlBody {
				return c.Status(http.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": "federation request too large"})
			}
			if len(c.Request().Header.ContentEncoding()) != 0 {
				// Cap expansion before hashing. The handler must see the same
				// bytes we verify, without decompressing the request again.
				decoded, err := c.Request().BodyUncompressedWithLimit(maxControlBody)
				if errors.Is(err, fasthttp.ErrBodyTooLarge) {
					return c.Status(http.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": "federation request too large"})
				}
				if err != nil {
					return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid federation body encoding"})
				}
				c.Request().Header.Del(fiber.HeaderContentEncoding)
				c.Request().SetBodyRaw(decoded)
			}
		}
		payload := signingPayload(c.Method(), fedPath, ts, nonce, c.Body())

		ctx, cancel := context.WithTimeout(c.Context(), 10*time.Second)
		defer cancel()
		info, err := s.discovery.Lookup(ctx, domain, false)
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": domain, "stage": "discovery"})
			return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "could not verify requesting instance"})
		}
		ok := info.KeyID == keyID && verifyDecodedSignature(info.PublicKey, payload, sig)
		if !ok {
			// The peer may have rotated its key: refresh once before giving up.
			if fresh, ferr := s.discovery.Lookup(ctx, domain, true); ferr == nil {
				info = fresh
				ok = info.KeyID == keyID && verifyDecodedSignature(info.PublicKey, payload, sig)
			}
		}
		if !ok {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "invalid federation signature"})
		}
		var set bool
		var rerr error
		if scyllaAuth := cluster.ScyllaLeaseAuthority(); scyllaAuth != nil {
			set, rerr = cluster.ClaimFederationNonce(ctx, *scyllaAuth, domain, nonce, 2*MaxClockSkewSeconds*time.Second)
		} else {
			if s.redis == nil {
				return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "replay protection unavailable"})
			}
			set, rerr = s.redis.SetNX(ctx, "fed:nonce:"+domain+":"+nonce, "1", 2*MaxClockSkewSeconds*time.Second).Result()
		}
		if rerr != nil {
			logger.Err("federation", rerr, map[string]any{"peer": domain, "stage": "nonce"})
			return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "replay protection unavailable"})
		}
		if !set {
			return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "replayed request"})
		}
		c.Locals(localsKeyDomain, domain)
		return c.Next()
	}
}
