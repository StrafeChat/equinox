package federation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/announcements"
)

type authorizeAnnouncement struct {
	Announcements
	allowed []int64
	err     error
}

func (a *authorizeAnnouncement) AllowedRemoteHooks(context.Context, int64, string, []int64) ([]int64, error) {
	return a.allowed, a.err
}

func TestAnnouncementOutboxRechecksAtSendTime(t *testing.T) {
	a := &authorizeAnnouncement{}
	s := &Service{announce: a, fcfg: config.FederationConfig{Domain: "home.example"}}
	d := AnnouncementDelivery{Op: announcements.OpCreate, Room: RoomRef{OriginDomain: "home.example", OriginRoomID: "10"}, Message: "30", Webhooks: []string{"7", "8"}, Content: "news"}
	raw, _ := json.Marshal(d)
	// No final recipients: no call to the network client, which is deliberately nil.
	if err := s.deliverWith(context.Background(), "c.example", "POST", "/announcements/deliver", json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
	a.allowed = []int64{8}
	got, err := s.pendingAnnouncement(context.Background(), "c.example", raw)
	out, ok := got.(*AnnouncementDelivery)
	if err != nil || !ok || len(out.Webhooks) != 1 || out.Webhooks[0] != "8" || out.Content != "news" {
		t.Fatalf("filtered delivery: %+v, %v", got, err)
	}
	a.err = errors.New("unavailable")
	if got, err := s.pendingAnnouncement(context.Background(), "c.example", raw); err == nil || got != nil {
		t.Fatalf("unverified delivery: %+v, %v", got, err)
	}
	for _, op := range []string{announcements.OpDelete, announcements.OpGone} {
		d = AnnouncementDelivery{Op: op, Room: d.Room, Message: "30", Webhooks: d.Webhooks}
		raw, _ = json.Marshal(d)
		if got, err := s.pendingAnnouncement(context.Background(), "c.example", raw); err != nil || got == nil {
			t.Fatalf("%s blocked on authorization: %v", op, err)
		}
	}
}
