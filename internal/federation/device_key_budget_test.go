package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/devices"
)

type budgetDeviceStore struct {
	devices.Repository
	takes atomic.Int64
}

func (r *budgetDeviceStore) TakeOneTimeKey(context.Context, int64, int64) (*devices.OneTimeKey, error) {
	r.takes.Add(1)
	return nil, nil
}

type budgetEligible struct{}

func (budgetEligible) CanExchangeKeys(context.Context, int64, int64) (bool, error) { return true, nil }
func (budgetEligible) IsBot(context.Context, int64) (bool, error)                  { return false, nil }

// The same signed peer cannot renew an actor's allowance by changing a target's
// spelling or landing on a different API replica. Authority/relationship middleware
// is stubbed here; recipient routing, budget accounting and the HTTP responses are real.
func TestFederatedKeyBudgetLive(t *testing.T) {
	raw := os.Getenv("DEVICES_TEST_REDIS")
	if raw == "" {
		t.Skip("set DEVICES_TEST_REDIS for shared inbound admission")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()
	cfg := new(config.Config)
	cfg.Federation.Domain = "home.test"
	cfg.Database.Redis.CachePrefix = fmt.Sprintf("fedKeyBudgetTest:%d:", time.Now().UnixNano())
	key := cfg.Database.Redis.CachePrefix + "device-key-budget:v1:claim:999"
	defer func() {
		if err := rdb.Del(context.Background(), key).Err(); err != nil {
			t.Error(err)
		}
	}()
	r := new(budgetDeviceStore)
	replica := func() *fiber.App {
		svc := &Service{fcfg: cfg.Federation, devSvc: devices.NewService(r, rdb, cfg), users: &profileTestUsers{byID: map[int64]*auth.User{999: shadowUser(999, 8, "peer.test")}}}
		h := NewHandler(svc).WithKeyGate(budgetEligible{})
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error { c.Locals(localsKeyDomain, "peer.test"); return c.Next() })
		app.Post("/keys/claim", h.KeysClaim)
		return app
	}
	post := func(app *fiber.App, actor, target string, n int) (int, string) {
		asks := map[string]string{}
		for i := range n {
			asks[strconv.Itoa(100+i)] = "signed_curve25519"
		}
		b, _ := json.Marshal(KeysClaim{Requester: actor, OneTimeKeys: map[string]map[string]string{target: asks}})
		req := httptest.NewRequest(http.MethodPost, "/keys/claim", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode, res.Header.Get("Retry-After")
	}
	a, b := replica(), replica()
	if code, _ := post(a, "@8:peer.test", "@2:home.test", 32); code != 200 {
		t.Fatalf("first: %d", code)
	}
	if code, wait := post(b, "@008:PEER.TEST", "002", 1); code != 429 || wait == "" {
		t.Fatalf("same actor/target on second replica: status %d, Retry-After %q", code, wait)
	}
	if r.takes.Load() != 32 {
		t.Fatalf("denied claim still touched a key (%d total)", r.takes.Load())
	}
}
