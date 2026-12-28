package unfurl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/media"
	"github.com/StrafeChat/equinox/internal/redistest"
)

func TestPreviewMedia(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><head><title>Example</title>
 <meta property="og:image" content="https://images.example/track.png">
 <meta property="og:image:width" content="800"><meta property="og:image:height" content="600">
 <meta property="og:video" content="https://images.example/track.mp4">
 <meta property="og:video:type" content="video/mp4">
 <link rel="icon" href="https://images.example/icon.png"></head></html>`)
	}))
	defer page.Close()
	redis, cache := redistest.New()
	svc := NewService(redis)
	svc.client = page.Client()
	cfg := &config.Config{}
	cfg.Media.Enabled = true
	for _, base := range []string{"https://chat.example/api", "", "disabled"} {
		cfg.Media.Key = "test-key-" + base
		cfg.Media.Enabled = base != "disabled"
		cfg.Federation.PublicURL = base
		proxy, err := media.New(t.Context(), cfg, redis)
		if err != nil {
			t.Fatal(err)
		}
		app := fiber.New()
		app.Get("/unfurl", NewHandler(svc, proxy).Get)
		res, err := app.Test(httptest.NewRequest("GET", "/unfurl?url="+url.QueryEscape(page.URL), nil))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || strings.Contains(string(body), "images.example") {
			t.Fatalf("response %d %s, %v", res.StatusCode, body, err)
		}
		var got struct {
			Metadata
			Proxied  bool `json:"media_proxied"`
			HasVideo bool `json:"has_video"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if !cache.HasString(cacheKey(page.URL)) || got.Title != "Example" || got.Video != nil || got.VideoType != "" || !got.HasVideo {
			t.Fatalf("unexpected card %s", body)
		}
		page.Close()
		if proxy == nil {
			if got.Image != nil || got.Icon != "" || got.Proxied {
				t.Fatalf("proxy disabled: %s", body)
			}
			continue
		}
		if !got.Proxied || got.Image == nil || got.Image.Width != 800 || got.Image.Height != 600 || got.Image.URL != proxy.ProxyURL("https://images.example/track.png") || got.Icon != proxy.ProxyURL("https://images.example/icon.png") {
			t.Fatalf("incorrect proxy addresses: %s", body)
		}
	}
}
