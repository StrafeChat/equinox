package routes

import (
	"encoding/json"
	"net/http/httptest"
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

// Run against a disposable Redis. Each test uses a unique bucket or account.
func useTestLimiterRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("REDIS_LIMITS_TEST_ADDR")
	if addr == "" {
		t.Skip("set REDIS_LIMITS_TEST_ADDR to exercise the shared limiter")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	old := limiterRedis.Swap(rdb)
	t.Cleanup(func() { initLimiterStorage(old); rdb.Close() })
	return rdb
}

func TestRedisLimiterReplicas(t *testing.T) {
	useTestLimiterRedis(t)
	bucket := "test_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var apps []*fiber.App
	for range 6 {
		app := fiber.New()
		app.Post("/test", securityLimiter(bucket, 3, time.Minute, clientKey), func(c fiber.Ctx) error { return c.SendStatus(204) })
		apps = append(apps, app)
	}

	var admitted atomic.Int32
	var wg sync.WaitGroup
	for _, app := range apps {
		wg.Go(func() {
			for range 2 {
				res, err := app.Test(httptest.NewRequest("POST", "/test", nil))
				if err != nil {
					t.Error(err)
					return
				}
				switch res.StatusCode {
				case 204:
					admitted.Add(1)
					if res.Header.Get("X-RateLimit-Limit") != "3" {
						t.Error("missing rate limit header")
					}
				case 429:
					var body struct {
						Retry int `json:"retry_after"`
					}
					if err := json.NewDecoder(res.Body).Decode(&body); err != nil || body.Retry < 1 || body.Retry > 60 || strconv.Itoa(body.Retry) != res.Header.Get("Retry-After") {
						t.Errorf("invalid retry response: %+v, %v", body, err)
					}
				default:
					t.Errorf("unexpected HTTP %d", res.StatusCode)
				}
				res.Body.Close()
			}
		})
	}
	wg.Wait()
	if n := admitted.Load(); n != 3 {
		t.Fatalf("replicas admitted %d, want 3", n)
	}
}

func TestRedisLimiterScopes(t *testing.T) {
	rdb := useTestLimiterRedis(t)
	account := time.Now().UnixNano()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, &auth.User{ID: account})
		return c.Next()
	})
	for _, path := range []string{"/a/:id", "/b/:id"} {
		app.Post(path, perUserLimiter(1, time.Minute), perUserLimiter(1, time.Hour), func(c fiber.Ctx) error { return c.SendStatus(204) })
	}
	check := func(path string, want int) {
		t.Helper()
		res, err := app.Test(httptest.NewRequest("POST", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s: HTTP %d, want %d", path, res.StatusCode, want)
		}
	}
	check("/a/1", 204)
	check("/a/2", 429)
	check("/b/2", 204)
	rdb.Close()
	check("/b/3", 503)
}
