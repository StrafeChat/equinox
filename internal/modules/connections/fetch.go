package connections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/safehttp"
)

const (
	fetchTimeout = 8 * time.Second
	maxBody      = 256 * 1024
	userAgent    = "Strafe connections (+https://github.com/StrafeChat)"
)

// fetcher makes the outbound requests verification needs, through safehttp: public addresses
// only (checked at dial time, so redirects and DNS rebinding are covered), bounded in time and
// size. AllowPrivate is for development instances on one machine.
type fetcher struct {
	client *http.Client
	// lookupTXT is the TXT lookup (net.DefaultResolver; tests replace it).
	lookupTXT func(ctx context.Context, name string) ([]string, error)
}

func newFetcher(allowPrivate bool) *fetcher {
	return &fetcher{
		client:    safehttp.NewClient(safehttp.ClientOptions{Timeout: fetchTimeout, MaxRedirects: 3, AllowPrivate: allowPrivate}),
		lookupTXT: net.DefaultResolver.LookupTXT,
	}
}

// StatusError is a non-2xx answer.
type StatusError struct{ Status int }

func (e *StatusError) Error() string { return fmt.Sprintf("status %d", e.Status) }

// do sends a request and reads at most maxBody of the answer.
func (f *fetcher) do(req *http.Request) ([]byte, http.Header, error) {
	req.Header.Set("User-Agent", userAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxBody {
		return nil, nil, errors.New("answer too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return body, resp.Header, &StatusError{Status: resp.StatusCode}
	}
	return body, resp.Header, nil
}

// get fetches a URL with an Accept header.
func (f *fetcher) get(ctx context.Context, rawURL, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	body, _, err := f.do(req)
	return body, err
}

// getJSON fetches and decodes JSON.
func (f *fetcher) getJSON(ctx context.Context, rawURL, accept string, out any) error {
	if accept == "" {
		accept = "application/json"
	}
	body, err := f.get(ctx, rawURL, accept)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// postForm posts a form and returns the answer, its headers and its status error (if any).
func (f *fetcher) postForm(ctx context.Context, rawURL string, form url.Values, headers map[string]string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return f.do(req)
}

// txt looks up a name's TXT records.
func (f *fetcher) txt(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return f.lookupTXT(ctx, name)
}

// isHTTPS reports whether a URL is an absolute https URL with a host.
func isHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}
