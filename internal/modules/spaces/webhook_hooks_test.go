package spaces

import (
	"context"
	"testing"
)

// Every way a membership ends tells the webhooks module, which takes a bot's webhooks and
// bridges with it (webhooks.MemberRemoved). Removing a bot from a space is a kick; deleting an
// account (or an application, whose bot goes through the same pipeline) is RemoveAccount.

// banRepo is the hook world's repo with somewhere to put a ban.
type banRepo struct {
	*hookRepo
	bans []SpaceBan
}

func (r *banRepo) CreateBan(_ context.Context, b *SpaceBan) error {
	r.bans = append(r.bans, *b)
	return nil
}

type recordingWebhookHooks struct{ removed [][2]int64 }

func (h *recordingWebhookHooks) RoomEncryptionChanged(context.Context, int64, int64, bool) {}
func (h *recordingWebhookHooks) RoomRemoved(context.Context, int64, int64)                 {}
func (h *recordingWebhookHooks) RoomAccessNarrowed(context.Context, int64, int64)          {}
func (h *recordingWebhookHooks) MemberRemoved(_ context.Context, spaceID, userID int64) {
	h.removed = append(h.removed, [2]int64{spaceID, userID})
}

func TestEveryRemovalTellsTheWebhooksModule(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(s *Service) error{
		"leave": func(s *Service) error { return s.LeaveSpace(ctx, rfPlainID, rfSpace) },
		"kick":  func(s *Service) error { return s.KickMember(ctx, rfOwnerID, rfSpace, rfPlainID) },
		"ban":   func(s *Service) error { return s.BanMember(ctx, rfOwnerID, rfSpace, rfPlainID, 0, "spam") },
		"account deletion": func(s *Service) error {
			_, err := s.RemoveAccount(ctx, rfPlainID, rfSpace)
			return err
		},
	}
	for name, remove := range cases {
		t.Run(name, func(t *testing.T) {
			w := newHookWorld()
			w.svc.repo = &banRepo{hookRepo: &hookRepo{w.repo}}
			w.svc.SetFederator(&leavingFed{visFed: w.fed})
			hooks := &recordingWebhookHooks{}
			w.svc.SetWebhookHooks(hooks)
			if err := remove(w.svc); err != nil {
				t.Fatal(err)
			}
			if len(hooks.removed) != 1 || hooks.removed[0] != [2]int64{rfSpace, rfPlainID} {
				t.Fatalf("webhooks module saw %v, want one removal of %d from %d", hooks.removed, rfPlainID, rfSpace)
			}
		})
	}
}
