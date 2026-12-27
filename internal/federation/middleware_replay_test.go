package federation

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/redistest"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

func TestRequireInstanceRequiresReplayStore(t *testing.T) {
	for _, mode := range []string{"healthy", "unavailable", "missing"} {
		t.Run(mode, func(t *testing.T) {
			cfg := config.FederationConfig{Enabled: true, Domain: "a.example"}
			signer := testSigner(t)
			svc := &Service{fcfg: cfg, discovery: knownPeer(cfg, "b.example", signer)}
			switch mode {
			case "healthy":
				svc.redis, _ = redistest.New()
			case "unavailable":
				svc.redis = redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 10 * time.Millisecond})
			}
			if svc.redis != nil {
				defer svc.redis.Close()
			}
			calls := 0
			app := fiber.New()
			app.Post(BasePath+"/probe", svc.RequireInstance(), func(c fiber.Ctx) error { calls++; return c.SendStatus(http.StatusNoContent) })
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			request := func() int {
				req := httptest.NewRequest(http.MethodPost, BasePath+"/probe", nil)
				req.Header.Set(HeaderInstance, "b.example")
				req.Header.Set(HeaderTimestamp, ts)
				req.Header.Set(HeaderNonce, "same-nonce")
				req.Header.Set(HeaderSignature, signer.KeyID+"="+signer.Sign(signingPayload(http.MethodPost, "/probe", ts, "same-nonce", nil)))
				res, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				return res.StatusCode
			}
			first, second := request(), request()
			if mode == "healthy" {
				if first != 204 || second != 401 || calls != 1 {
					t.Fatalf("statuses %d/%d, calls %d", first, second, calls)
				}
			} else if first != 503 || second != 503 || calls != 0 {
				t.Fatalf("statuses %d/%d, calls %d", first, second, calls)
			}
		})
	}
}

func TestMalformedSignatureNeedsNoDiscovery(t *testing.T) {
	// With no discovery client, a request reaching lookup would panic.
	svc := &Service{fcfg: config.FederationConfig{Enabled: true, Domain: "a.example"}}
	app := fiber.New()
	app.Get(BasePath+"/probe", svc.RequireInstance())
	req := httptest.NewRequest(http.MethodGet, BasePath+"/probe", nil)
	req.Header.Set(HeaderInstance, "b.example")
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set(HeaderNonce, "test")
	req.Header.Set(HeaderSignature, KeyID+"=invalid")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("got HTTP %d", res.StatusCode)
	}
}

func TestFederationCompressedControlBody(t *testing.T) {
	cfg := config.FederationConfig{Enabled: true, Domain: "a.example"}
	signer := testSigner(t)
	rdb, _ := redistest.New()
	defer rdb.Close()
	svc := &Service{fcfg: cfg, redis: rdb, discovery: knownPeer(cfg, "b.example", signer)}
	app := fiber.New(fiber.Config{BodyLimit: 8 << 20})
	app.Post(BasePath+"/probe", svc.RequireInstance(), func(c fiber.Ctx) error {
		if string(c.Body()) != "{}" {
			return c.SendStatus(400)
		}
		return c.SendStatus(204)
	})
	for _, tc := range []struct {
		body string
		want int
	}{{"{}", 204}, {strings.Repeat(" ", maxControlBody+1), 413}} {
		var compressed bytes.Buffer
		z := gzip.NewWriter(&compressed)
		if _, err := z.Write([]byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, BasePath+"/probe", &compressed)
		ts, nonce := strconv.FormatInt(time.Now().Unix(), 10), newNonce()
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set(HeaderInstance, "b.example")
		req.Header.Set(HeaderTimestamp, ts)
		req.Header.Set(HeaderNonce, nonce)
		req.Header.Set(HeaderSignature, signer.KeyID+"="+signer.Sign(signingPayload(http.MethodPost, "/probe", ts, nonce, []byte(tc.body))))
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Fatalf("decoded %d bytes: HTTP %d, want %d", len(tc.body), res.StatusCode, tc.want)
		}
	}
}
