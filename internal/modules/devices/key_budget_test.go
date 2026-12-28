package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func keyBudgetApp(s *Service, actor int64) *fiber.App {
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: actor})
		return c.Next()
	})
	h := NewHandler(s, nil)
	app.Post("/keys/claim", h.ClaimKeys)
	app.Post("/keys/query", h.QueryKeys)
	return app
}

func TestKeyBudgetHTTPFailClosed(t *testing.T) {
	r := &keyRepo{taken: map[int64]int{}}
	app := keyBudgetApp(NewService(r, nil, nil), 1)
	for _, tc := range []struct{ path, body string }{
		{"/keys/claim", `{"one_time_keys":{"2":{"5":"signed_curve25519"}}}`},
		{"/keys/query", `{"device_keys":{"2":[]}}`},
	} {
		if status, out := call(t, app, http.MethodPost, tc.path, tc.body); status != 503 || out["device_keys"] != nil {
			t.Fatalf("%s without a budget store: %d %#v", tc.path, status, out)
		}
	}
	// A store was configured but lost: never fall back to per-process counters.
	closed := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	_ = closed.Close()
	configured := keyBudgetApp(NewService(r, closed, nil), 1)
	if code, _ := call(t, configured, http.MethodPost, "/keys/claim", `{"one_time_keys":{"2":{"5":"signed_curve25519"}}}`); code != 503 {
		t.Fatalf("configured but closed Redis: %d", code)
	}
	if len(r.tried) != 0 {
		t.Fatal("touched one-time keys without an authoritative budget")
	}
	// Own-device management isn't a peer exchange.
	if status, _ := call(t, app, http.MethodPost, "/keys/query", `{"device_keys":{"1":[]}}`); status != 200 {
		t.Fatalf("own devices: %d", status)
	}
}

// One request must not take two keys for one target device under different spellings.
func TestKeyBudgetDuplicateClaim(t *testing.T) {
	r := &keyRepo{taken: map[int64]int{}}
	s := &Service{repo: r, budget: func(context.Context, int64, keyOperation, map[int64]int) error {
		t.Fatal("duplicate device reached budget storage")
		return nil
	}}
	a := map[string]string{}
	for d := range claimBudget.limit() {
		a[strconv.Itoa(d+1)] = "signed_curve25519"
	}
	b, _ := json.Marshal(ClaimKeysInput{OneTimeKeys: map[string]map[string]string{
		"2": a, "@002:home.test": {"001": "signed_curve25519"},
	}})
	code, _ := call(t, keyBudgetApp(s, 1), http.MethodPost, "/keys/claim", string(b))
	if code != 400 || len(r.tried) != 0 {
		t.Fatalf("duplicate: status=%d takes=%d", code, len(r.tried))
	}
}

// A peer refusal should be an explicit failure for that domain, not an empty
// list (which tells an engine to forget known devices) or the loss of local results.
type budgetRefusingPeer struct{ peers }

func (budgetRefusingPeer) QueryRemote(context.Context, string, int64, map[string][]string) (*QueryKeysOutput, error) {
	return nil, &KeyRateLimitError{}
}
func (budgetRefusingPeer) ClaimRemote(context.Context, string, int64, map[string]map[string]string) (*ClaimKeysOutput, error) {
	return nil, &KeyRateLimitError{}
}

func TestKeyBudgetMixedFederationResult(t *testing.T) {
	r := &keyRepo{taken: map[int64]int{}}
	s := &Service{repo: r, router: budgetRefusingPeer{}, budget: admitKeyBudget}
	ctx := context.Background()
	q, err := s.QueryKeys(ctx, 1, map[string][]string{"2": nil, "@8:up.test": nil})
	if err != nil {
		t.Fatal(err)
	}
	const limited = `{"errcode":"M_LIMIT_EXCEEDED"}`
	if len(q.DeviceKeys["2"]) != 1 || string(q.Failures["up.test"]) != limited {
		t.Fatalf("query: %+v", q)
	}
	h := NewHandler(s, nil)
	h.answerRefused(ctx, map[string][]string{"@8:up.test": nil}, q)
	if _, ok := q.DeviceKeys["@8:up.test"]; ok {
		t.Fatal("remote budget refusal became an empty device list")
	}
	c, err := s.ClaimKeys(ctx, 1, map[string]map[string]string{"2": {"5": "signed_curve25519"}, "@8:up.test": {"5": "signed_curve25519"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.OneTimeKeys["2"]) != 1 || string(c.Failures["up.test"]) != limited {
		t.Fatalf("claim: %+v", c)
	}
}

// A fixed-window admission is shared across replicas and across local spellings.
// Set DEVICES_TEST_REDIS=redis://host:port/db; these tests touch only a fresh prefix.
func TestKeyBudgetLiveRedis(t *testing.T) {
	raw := os.Getenv("DEVICES_TEST_REDIS")
	if raw == "" {
		t.Skip("set DEVICES_TEST_REDIS for the Redis admission contract")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := context.Background()
	prefix := fmt.Sprintf("keyBudgetTest:%d:", time.Now().UnixNano())
	t.Cleanup(func() {
		for _, user := range []string{"1", "7"} {
			for _, op := range []keyOperation{queryBudget, claimBudget} {
				if err := rdb.Del(ctx, prefix+"device-key-budget:v1:"+string(op)+":"+user).Err(); err != nil {
					t.Error(err)
				}
			}
		}
	})
	r := &keyRepo{taken: map[int64]int{}}
	s1 := &Service{repo: r, budget: redisKeyBudget(rdb, prefix)}
	s2 := &Service{repo: r, budget: redisKeyBudget(rdb, prefix)}
	app := keyBudgetApp(s1, 1)
	devices := map[string]string{}
	for d := 1; d <= claimBudget.limit()-1; d++ {
		devices[strconv.Itoa(d)] = "signed_curve25519"
	}
	body, _ := json.Marshal(ClaimKeysInput{OneTimeKeys: map[string]map[string]string{"@2:HERE.TEST": devices}})
	if code, _ := call(t, app, "POST", "/keys/claim", string(body)); code != 200 {
		t.Fatalf("initial weighted claim: %d", code)
	}
	// Of concurrent requests for the last unit, just one replica may take the key.
	var wg sync.WaitGroup
	var passed, refused atomic.Int32
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc := []*Service{s1, s2}[i%2]
			target := []string{"@2:here.test", "002"}[i%2]
			_, e := svc.ClaimKeys(ctx, 1, map[string]map[string]string{target: {"99": "signed_curve25519"}})
			var limited *KeyRateLimitError
			switch {
			case e == nil:
				passed.Add(1)
			case errors.As(e, &limited):
				refused.Add(1)
			default:
				t.Errorf("claim: %v", e)
			}
		}()
	}
	wg.Wait()
	if passed.Load() != 1 || refused.Load() != 11 || r.tried[99] != 1 {
		t.Fatalf("passed=%d refused=%d takes=%d", passed.Load(), refused.Load(), r.tried[99])
	}
	// A refused batch must not take a key from an otherwise eligible target.
	code, denied := call(t, app, "POST", "/keys/claim", `{"one_time_keys":{"2":{"5":"signed_curve25519"},"3":{"701":"signed_curve25519"}}}`)
	if code != 429 || denied["retry_after"] == nil || r.tried[701] != 0 {
		t.Fatalf("refusal: %d %+v, took %d", code, denied, r.tried[701])
	}
	// A fresh large-device bootstrap is not forced into smaller requests by
	// the peer budget. It does spend the full window for subsequent claims.
	large := make(map[string]string)
	for i := range claimBudget.limit() + 5 {
		large[strconv.Itoa(200+i)] = "signed_curve25519"
	}
	if _, err := s2.ClaimKeys(ctx, 7, map[string]map[string]string{"4": large}); err != nil {
		t.Fatalf("fresh large bootstrap: %v", err)
	}
	if _, err := s2.ClaimKeys(ctx, 7, map[string]map[string]string{"4": {"77": "signed_curve25519"}}); err == nil || r.tried[77] != 0 {
		t.Fatal("large bootstrap did not spend the full window")
	}

	// Separate targets, actors and query-vs-claim budgets still work.
	for _, pair := range [][2]int64{{1, 3}, {7, 2}} {
		if _, err := s2.ClaimKeys(ctx, pair[0], map[string]map[string]string{strconv.FormatInt(pair[1], 10): {"5": "signed_curve25519"}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < queryBudget.limit(); i++ {
		if _, err := s1.QueryKeys(ctx, 1, map[string][]string{"2": nil}); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := call(t, app, "POST", "/keys/query", `{"device_keys":{"@2:here.test":[]}}`); code != 429 || out["retry_after"] == nil || out["device_keys"] != nil {
		t.Fatalf("query refusal: %d %+v", code, out)
	}
}
