package instance

import (
	"context"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"testing"
)

type nameUsers struct {
	auth.UserRepository
	user   *auth.User
	writes int
}

func (r *nameUsers) GetByID(context.Context, int64) (*auth.User, error) { return r.user, nil }
func (r *nameUsers) UpdateProfile(_ context.Context, _ int64, p *auth.ProfileUpdate) (*auth.User, error) {
	r.writes++
	r.user.DisplayName = *p.DisplayName
	return r.user, nil
}
func TestExistingSystemAccountNameFollowsConfiguration(t *testing.T) {
	r := &nameUsers{user: &auth.User{ID: 42, Username: "system", DisplayName: "old.example", Email: "system@old.example", System: true}}
	cfg := &config.Config{}
	cfg.Mail.InstanceName = "new.example"
	s := &Service{cfg: cfg, mod: &ModerationDeps{Users: r}}
	for range 2 {
		if err := s.ensureSystemUser(context.Background(), 42); err != nil {
			t.Fatal(err)
		}
	}
	if r.user.DisplayName != "new.example" || r.user.ID != 42 || r.user.Email != "system@old.example" || r.user.Username != "system" || r.writes != 1 {
		t.Fatalf("unexpected rename: %+v, writes=%d", r.user, r.writes)
	}
	r.user.System = false
	cfg.Mail.InstanceName = "another.example"
	if err := s.ensureSystemUser(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if r.writes != 1 {
		t.Fatal("renamed a person")
	}
}
