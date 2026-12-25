package endpoints

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/StrafeChat/equinox/internal/safehttp"
)

const (
	// interactionWait is how long a bot has to answer an interaction. Someone is looking at a
	// spinner, and their client gives up after six seconds.
	interactionWait = 3 * time.Second
	eventWait       = 10 * time.Second
	maxAnswer       = 1 << 20

	// The names Discord gives these headers, so what its libraries verify requests with works.
	headerSignature = "X-Signature-Ed25519"
	headerTimestamp = "X-Signature-Timestamp"
	userAgent       = "StrafeChat-Bots/1.0"
)

// Reply is what came of a request to an endpoint.
type Reply struct {
	Status int
	Body   []byte
	// Error is one of Failed*, "" when the endpoint accepted the request.
	Error  string
	Detail string
	Took   time.Duration
	// Reached: the endpoint got the request, whatever it made of it.
	Reached bool
}

// Refuse marks an accepted request as failed after all: the answer in it is no good.
func (r *Reply) Refuse(detail string) {
	if n := []rune(detail); len(n) > 300 {
		detail = string(n[:300]) + "…"
	}
	r.Error, r.Detail = FailedAnswer, detail
}

func newClient(allowPrivate bool) *http.Client {
	return safehttp.NewClient(safehttp.ClientOptions{Timeout: eventWait, AllowPrivate: allowPrivate, KeepAlive: true})
}

// keyOf is what signs a bot's requests. It is worked out from the instance's key, so it is
// stored nowhere and never changes.
func keyOf(instanceKey []byte, botID int64) ed25519.PrivateKey {
	h := hmac.New(sha256.New, instanceKey)
	h.Write([]byte("strafe-bot-endpoint-v1\n" + strconv.FormatInt(botID, 10)))
	return ed25519.NewKeyFromSeed(h.Sum(nil))
}

func signature(key ed25519.PrivateKey, timestamp string, body []byte) string {
	return hex.EncodeToString(ed25519.Sign(key, append([]byte(timestamp), body...)))
}

// post makes one signed request. forge spoils the signature.
func (s *Service) post(ctx context.Context, e *Endpoint, body any, wait time.Duration, forge bool) *Reply {
	started := time.Now()
	r := &Reply{}
	defer func() { r.Took = time.Since(started) }()
	raw, err := json.Marshal(body)
	if err != nil {
		r.Refuse(err.Error())
		return r
	}
	key, err := s.key(ctx, e.BotID)
	if err != nil {
		r.Error = FailedConnect
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	// The transport's goroutine writes it, which may still run after a timeout.
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) { wrote.Store(i.Err == nil) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL, bytes.NewReader(raw))
	if err != nil {
		r.Error = FailedConnect
		return r
	}
	at := strconv.FormatInt(s.now().Unix(), 10)
	signed := raw
	if forge {
		signed = append([]byte("not "), raw...)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set(headerTimestamp, at)
	req.Header.Set(headerSignature, signature(key, at, signed))
	resp, err := s.client.Do(req)
	r.Reached = wrote.Load()
	if err != nil {
		r.Error = failure(err)
		return r
	}
	defer resp.Body.Close()
	r.Status = resp.StatusCode
	if r.Status < 200 || r.Status > 299 {
		r.Error = FailedStatus
		return r
	}
	r.Body, err = io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	switch {
	case err != nil:
		r.Error = failure(err)
	case len(r.Body) > maxAnswer:
		r.Body, r.Error = nil, FailedSize
	}
	return r
}

func failure(err error) string {
	var bad *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var timeout net.Error
	switch {
	case errors.Is(err, safehttp.ErrBlockedAddress):
		return FailedBlocked
	case errors.Is(err, safehttp.ErrTooManyRedirects):
		return FailedRedirect
	case errors.As(err, &bad), errors.As(err, &record):
		return FailedTLS
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return FailedTimeout
	}
	return FailedConnect
}

// check asks an address whether it is a bot's: it has to answer a signed ping and refuse one
// whose signature is wrong. So nobody can point the instance at a stranger, and a bot that
// believes anyone never goes live.
func (s *Service) check(ctx context.Context, e *Endpoint) *Reply {
	ping := map[string]any{"type": typePing, "application_id": formatID(e.ApplicationID)}
	r := s.post(ctx, e, ping, eventWait, false)
	if r.Error != "" {
		return r
	}
	var pong struct {
		Type int `json:"type"`
	}
	if json.Unmarshal(r.Body, &pong) != nil || pong.Type != typePing {
		r.Error = FailedAnswer
		return r
	}
	if forged := s.post(ctx, e, ping, eventWait, true); forged.Status != http.StatusUnauthorized {
		forged.Took += r.Took
		// One that did not answer at all is not one that believes anyone.
		if forged.Status != 0 {
			forged.Error = FailedSignature
		}
		return forged
	}
	return r
}
