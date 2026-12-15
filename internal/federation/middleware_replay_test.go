package federation

import (
	"net/http"
	"net/http/httptest"
	"strconv"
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
