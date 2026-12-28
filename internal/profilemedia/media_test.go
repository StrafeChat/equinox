package profilemedia

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
)

type memIndex struct{ alive, retired map[string]bool }

func (m memIndex) Tracked(_ context.Context, _ int64, _ Slot, key string) (bool, error) {
	return m.alive[key], nil
}
func (m memIndex) Remember(_ context.Context, _ int64, _ Slot, k string) error {
	m.alive[k] = true
	return nil
}
func (m memIndex) Retire(_ context.Context, _ int64, _ Slot, k string) error {
	m.retired[k] = true
	return nil
}
func (m memIndex) Forget(_ context.Context, _ int64, _ Slot, k string) error {
	delete(m.alive, k)
	delete(m.retired, k)
	return nil
}
func (m memIndex) Keys(_ context.Context, _ int64, _ Slot) ([]string, error) {
	var a []string
	for k := range m.alive {
		a = append(a, k)
	}
	return a, nil
}
func TestRetireOnlyExactOwnedObject(t *testing.T) {
	i := memIndex{map[string]bool{}, map[string]bool{}}
	failPUT, failDELETE := false, true
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong storage credential")
		}
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.Method {
		case "PUT":
			if failPUT {
				w.WriteHeader(503)
			} else {
				w.WriteHeader(201)
			}
		case "DELETE":
			if failDELETE {
				w.WriteHeader(503)
			} else {
				w.WriteHeader(204)
			}
		}
	}))
	defer srv.Close()
	s := Store{Config: config.NebulaConfig{BaseURL: srv.URL, PublicURL: "https://cdn.test/base", UploadSecret: "test"}, Index: i}
	raw, err := s.Put(t.Context(), 42, Avatar, ".png", "image/png", strings.NewReader("x"), 1)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimPrefix(raw, "https://cdn.test/base/v1/")
	for _, foreign := range []string{strings.Replace(raw, "cdn.test", "remote.test", 1), strings.Replace(raw, "/42/", "/43/", 1), strings.Replace(raw, "avatars", "banners", 1), raw + "?x=1", raw + "#f", strings.Replace(raw, "profile-media", "%70rofile-media", 1), strings.Replace(raw, "/42/", "/42/../42/", 1), strings.Replace(raw, "profile-media/", "", 1), "https://cdn.test/base/v1/profile-media/avatars/42/" + strings.Repeat("0", 32) + ".png"} {
		s.Release(t.Context(), 42, Avatar, foreign)
	}
	if len(requests) != 1 {
		t.Fatalf("foreign/legacy DELETEs: %v", requests)
	}
	s.Release(t.Context(), 42, Avatar, raw)
	if !i.retired[key] || !i.alive[key] {
		t.Fatal("failed delete lost the outstanding key")
	}
	failDELETE = false
	s.removeRetired(t.Context(), 42, Avatar, key)
	if len(i.alive)+len(i.retired) != 0 {
		t.Fatal("successful retry did not empty indexes")
	}
	failPUT = true
	if _, err := s.Put(t.Context(), 42, Banner, ".jpg", "image/jpeg", strings.NewReader("x"), 1); err == nil {
		t.Fatal("failed upload accepted")
	}
	if !strings.HasPrefix(requests[len(requests)-1], "DELETE /v1/profile-media/banners/42/") || len(i.alive) != 0 {
		t.Fatal("unpublished PUT not removed")
	}
}
func TestURLOnlyWritesCannotReattachDisposableFiles(t *testing.T) {
	for _, path := range []string{"/v1/profile-media/avatars/7/x.png", "/v1/%70rofile-media/avatars/7/x.png", "/v1/legacy/../profile-media/x", "/v1//profile-media/x", "/v1/profile-media%2fx"} {
		if Linkable("https://cdn.test" + path) {
			t.Errorf("accepted %s", path)
		}
	}
	if !Linkable("https://cdn.test/v1/attachments/7/photo.png") || !Linkable("") {
		t.Fatal("legacy link or clear rejected")
	}
}
