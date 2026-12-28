package auth

import (
	"fmt"
	"testing"
)

func TestProfileImagesScylla(t *testing.T) {
	r, db := scyllaDeleteAccountRepo(t)
	if err := db.Query("CREATE TABLE cluster_leases (name text PRIMARY KEY, owner_token text, generation bigint, lease_expires_at timestamp, updated_at timestamp)").Exec(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	u := &User{ID: 77, Username: "Alice", Email: "alice@example.test", Avatar: "original", Banner: "shared"}
	if err := r.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	stale, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan string, 6)
	start := make(chan struct{})
	for i := range cap(results) {
		go func() {
			<-start
			url := fmt.Sprint(i)
			_, old, err := r.ReplaceProfileImages(ctx, u.ID, &ProfileUpdate{Avatar: &url})
			if err != nil || old.Banner != "shared" {
				t.Errorf("replace: %+v %v", old, err)
			}
			results <- old.Avatar
		}()
	}
	close(start)
	retired := map[string]bool{}
	for range cap(results) {
		retired[<-results] = true
	}
	bio := "updated"
	if _, err := r.writeProfile(ctx, stale, &ProfileUpdate{Bio: &bio}, false); err != nil {
		t.Fatal(err)
	}
	got, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(retired) != cap(results) || !retired["original"] || retired[got.Avatar] || got.Banner != "shared" || got.Bio != bio {
		t.Fatalf("retired %v, current avatar %q banner %q bio %q", retired, got.Avatar, got.Banner, got.Bio)
	}
}
