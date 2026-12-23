package middleware

import (
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/timing"
)

// SlowRequest is how long a request may take before it is logged as slow, whatever
// LOG_LEVEL says, with the phases it spent its time in.
const SlowRequest = time.Second

// RequestLog logs each HTTP request when LOG_LEVEL is info or debug, and every slow one
// always. Each request carries a timing.Recorder: the phases services mark are sent back as
// Server-Timing (the browser's Timing tab shows where the wait was) and go in the slow log.
func RequestLog() fiber.Handler {
	return func(c fiber.Ctx) error {
		start := time.Now()
		rec := timing.New()
		c.SetContext(timing.With(c.Context(), rec))
		err := c.Next()
		elapsed := time.Since(start)
		status := c.Response().StatusCode()
		c.Set("Server-Timing", rec.Header())
		// An origin CORS already lets read the response (the web client, the desktop app) may
		// read its timing too; nobody else.
		if allowed := c.GetRespHeader(fiber.HeaderAccessControlAllowOrigin); allowed != "" {
			c.Set("Timing-Allow-Origin", allowed)
		}
		logger.Request(c.Method(), RedactPath(c.Path()), status, elapsed)
		if elapsed >= SlowRequest {
			logger.Warn("http", "slow request %s %s -> %d in %v: %s", c.Method(), RedactPath(c.Route().Path), status, elapsed.Round(time.Millisecond), rec.Summary())
		}
		return err
	}
}

// RedactPath keeps secrets that ride in a URL out of the log: a webhook's token
// (/webhooks/<id>/<token>/... -> /webhooks/<id>/[token]/...) and a data export's one-time
// ticket (/exports/<ticket> -> /exports/[ticket]). The literal /token (reset) and
// /messages/... (the header form) segments are not secrets and stay. Matching ignores case,
// as Fiber's routing does (/WEBHOOKS/<id>/<token> reaches the execute route too).
func RedactPath(path string) string {
	const exports = "/exports/"
	if i := strings.Index(strings.ToLower(path), exports); i >= 0 {
		return path[:i+len(exports)] + "[ticket]"
	}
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
