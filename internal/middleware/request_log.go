package middleware

import (
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/logger"
)

// RequestLog logs each HTTP request when LOG_LEVEL is info or debug.
func RequestLog() fiber.Handler {
	return func(c fiber.Ctx) error {
		start := time.Now()
		err := c.Next()
		status := c.Response().StatusCode()
		logger.Request(c.Method(), RedactPath(c.Path()), status, time.Since(start))
		return err
	}
}

// RedactPath keeps secrets that ride in a URL out of the log: a webhook's token
// (/webhooks/<id>/<token>/... -> /webhooks/<id>/[token]/...). The literal /token (reset) and
// /messages/... (the header form) segments are not secrets and stay. Matching ignores case,
// as Fiber's routing does (/WEBHOOKS/<id>/<token> reaches the execute route too).
func RedactPath(path string) string {
	const marker = "/webhooks/"
	i := strings.Index(strings.ToLower(path), marker)
	if i < 0 {
		return path
	}
	rest := path[i+len(marker):]
	idPart, tail, ok := strings.Cut(rest, "/")
	if !ok || tail == "" {
		return path
	}
	seg, after, hasAfter := strings.Cut(tail, "/")
	if strings.EqualFold(seg, "token") || strings.EqualFold(seg, "messages") {
		return path
	}
	out := path[:i] + path[i:i+len(marker)] + idPart + "/[token]"
	if hasAfter {
		out += "/" + after
	}
	return out
}
