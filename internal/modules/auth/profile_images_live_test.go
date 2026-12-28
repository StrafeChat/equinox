package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/profilemedia"
)

// Exercise actual NULL/empty CQL conditions, concurrent API replicas and migration
// 093 against an isolated Scylla keyspace; only Nebula is an HTTP test server.
func TestProfileImageLifecycleLive(t *testing.T) {
	r, db := scyllaAccountFixture(t, false)
	ctx := t.Context()
	for _, stmt := range []string{"INSERT INTO users (id, username, email) VALUES (9, 'owner', 'x@y.test')", "CREATE TABLE spaces (id bigint PRIMARY KEY, owner_id bigint, icon text, banner text)", "INSERT INTO spaces (id,owner_id) VALUES (9,42)"} {
		if err := db.Query(stmt).Exec(); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile("../../../migrations/093_profile_image_uploads.cql")
	if err != nil {
		t.Fatal(err)
	}
	var schema strings.Builder
	for line := range strings.SplitSeq(string(script), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			fmt.Fprintln(&schema, line)
		}
	}
	for stmt := range strings.SplitSeq(schema.String(), ";") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			if err := db.Query(stmt).Exec(); err != nil {
				t.Fatal(err)
			}
		}
	}
	var mu sync.Mutex
	objects := map[string]bool{}
	failDelete := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		k := q.URL.Path
		switch q.Method {
		case "PUT":
			io.Copy(io.Discard, q.Body)
			objects[k] = true
			w.WriteHeader(201)
		case "DELETE":
			if failDelete {
				w.WriteHeader(503)
				return
			}
			delete(objects, k)
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	idx := profilemedia.Manifest{DB: r.session}
	store := profilemedia.Store{Config: config.NebulaConfig{BaseURL: srv.URL, PublicURL: srv.URL, UploadSecret: "test"}, Index: idx}
	put := func(slot profilemedia.Slot) string {
		raw, err := store.Put(ctx, 9, slot, ".png", "image/png", strings.NewReader("x"), 1)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// Null initial slot; two independent callers then replace it. The predecessor
	// returned to each writer is the one Scylla actually displaced, not a cached value.
	set := func(raw string) error {
		_, err := r.UpdateProfile(ctx, 9, &ProfileUpdate{Avatar: &raw, Replaced: func(old map[profilemedia.Slot]string) {
			if len(old) > 0 && old[profilemedia.Avatar] != raw {
				store.Release(ctx, 9, profilemedia.Avatar, old[profilemedia.Avatar])
			}
		}})
		return err
	}
	if err := set(put(profilemedia.Avatar)); err != nil {
		t.Fatal(err)
	}
	a, b := put(profilemedia.Avatar), put(profilemedia.Avatar)
	start := make(chan struct{})
	done := make(chan error, 3)
	for _, raw := range []string{a, b} {
		go func() { <-start; done <- set(raw) }()
	}
	go func() {
		<-start
		bio := "new bio"
		_, err := r.UpdateProfile(ctx, 9, &ProfileUpdate{Bio: &bio})
		done <- err
	}()
	close(start)
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	u, err := r.GetByID(ctx, 9)
	if err != nil {
		t.Fatal(err)
	}
	if (u.Avatar != a && u.Avatar != b) || u.Bio != "new bio" {
		t.Fatalf("concurrent saves: avatar=%s, bio=%s", u.Avatar, u.Bio)
	}
	mu.Lock()
	count, live := len(objects), objects[strings.TrimPrefix(u.Avatar, srv.URL)]
	mu.Unlock()
	if count != 1 || !live {
		t.Fatalf("remaining %d objects, active image present %t", count, live)
	}
	mu.Lock()
	failDelete = true
	mu.Unlock()
	if err := set(""); err != nil {
		t.Fatal(err)
	}
	if got, err := idx.Keys(ctx, 9, profilemedia.Avatar); err != nil || len(got) != 1 {
		t.Fatalf("Nebula unavailable: missing retryable file: %v %v", got, err)
	}
	mu.Lock()
	failDelete = false
	mu.Unlock()
	// A fresh worker, with no in-memory state, sees the durable retirement.
	run, stop := context.WithCancel(ctx)
	defer stop()
	store.StartRetries(run, idx)
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := idx.Keys(ctx, 9, profilemedia.Avatar)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retry left %v", got)
		}
		time.Sleep(15 * time.Millisecond)
	}
	stop()
	if err := set(put(profilemedia.Avatar)); err != nil {
		t.Fatal(err)
	} // non-null, empty predecessor
	// A space under the same numeric id owns an independent partition.
	icon := put(profilemedia.SpaceIcon)
	if _, err := profilemedia.Swap(ctx, r.session, 9, []profilemedia.Slot{profilemedia.SpaceIcon}, "icon = ?", []any{icon}); err != nil {
		t.Fatal(err)
	}
	if err := profilemedia.CloseAccount(ctx, r.session, 9); err != nil {
		t.Fatal(err)
	}
	if _, err := profilemedia.Swap(ctx, r.session, 9, []profilemedia.Slot{profilemedia.Avatar}, "avatar = ?", []any{"too late"}); !errors.Is(err, profilemedia.ErrGone) {
		t.Fatalf("write through close fence: %v", err)
	}
	if err := db.Query("DELETE FROM users WHERE id = 9").Exec(); err != nil {
		t.Fatal(err)
	}
	store.Purge(ctx, 9, profilemedia.Avatar, profilemedia.Banner)
	if _, err := profilemedia.Swap(ctx, r.session, 9, []profilemedia.Slot{profilemedia.Avatar}, "avatar = ?", []any{"late"}); !errors.Is(err, profilemedia.ErrGone) {
		t.Fatalf("late swap after delete: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(objects) != 1 || !objects[strings.TrimPrefix(icon, srv.URL)] {
		t.Fatal("user purge touched space image or leaked user image")
	}
}
