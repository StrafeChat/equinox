package discordtemplate

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/permissions"
)

func TestParseCode(t *testing.T) {
	good := map[string]string{
		"hgM48av5Q69A":                                "hgM48av5Q69A",
		"  hgM48av5Q69A ":                             "hgM48av5Q69A",
		"https://discord.new/hgM48av5Q69A":            "hgM48av5Q69A",
		"discord.new/hgM48av5Q69A":                    "hgM48av5Q69A",
		"https://discord.com/template/hgM48av5Q69A":   "hgM48av5Q69A",
		"https://www.discord.com/template/abc123":     "abc123",
		"https://discordapp.com/template/abc123?x=1":  "abc123",
		"https://canary.discord.com/template/abc123/": "abc123",
	}
	for in, want := range good {
		got, err := ParseCode(in)
		if err != nil || got != want {
			t.Errorf("ParseCode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "a", "https://evil.example/template/abc123", "https://discord.com/invite/abc123",
		"https://discord.com/template/../../users/@me", "abc 123", "https://discord.new/a/b",
		"https://discord.com/template/abc%2F123",
	} {
		if got, err := ParseCode(in); !errors.Is(err, ErrInvalidCode) {
			t.Errorf("ParseCode(%q) = %q, %v; want ErrInvalidCode", in, got, err)
		}
	}
}

func TestPermissions(t *testing.T) {
	// View Channel, Send Messages, Read History, Add Reactions, Connect, Speak, Stream.
	in := uint64(1<<10 | 1<<11 | 1<<16 | 1<<6 | 1<<20 | 1<<21 | 1<<9)
	want := permissions.PermViewRoom | permissions.PermSendMessages | permissions.PermReadMessageHistory |
		permissions.PermAddReactions | permissions.PermConnect | permissions.PermSpeak | permissions.PermVideo
	if got := Permissions(in); got != want {
		t.Fatalf("Permissions = %b, want %b", got, want)
	}
	// Bits with no counterpart vanish: View Audit Log, Send TTS, Send Polls.
	if got := Permissions(1<<7 | 1<<12 | 1<<49); got != 0 {
		t.Fatalf("unmapped bits came through: %b", got)
	}
	if got := Permissions(1 << 33); got != permissions.PermManageEvents {
		t.Fatalf("Manage Events = %b", got)
	}
	if got := Permissions(1 << 40); got != permissions.PermTimeoutMembers {
		t.Fatalf("Time Out Members = %b", got)
	}
	if Permissions(^uint64(0))&permissions.PermMasquerade != 0 {
		t.Fatal("a template must never grant Masquerade")
	}
	// Administrator, Manage Webhooks (bit 31 on Strafe's side) and the thread bits map.
	got := Permissions(1<<3 | 1<<29 | 1<<34 | 1<<35 | 1<<36 | 1<<38)
	want = permissions.PermAdministrator | permissions.PermManageWebhooks | permissions.AllThreads
	if got != want {
		t.Fatalf("Permissions = %b, want %b", got, want)
	}
}

func TestFetch(t *testing.T) {
	body, err := os.ReadFile("testdata/friends.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/guilds/templates/hgM48av5Q69A":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case "/guilds/templates/broken":
			w.WriteHeader(http.StatusInternalServerError)
		case "/guilds/templates/moved":
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Unknown Guild Template","code":10057}`))
		}
	}))
	defer srv.Close()
	c := NewClient()
	c.BaseURL = srv.URL
	ctx := context.Background()

	tpl, err := c.Fetch(ctx, "hgM48av5Q69A")
	if err != nil {
		t.Fatal(err)
	}
	if tpl.Name != "Friends & Family" || len(tpl.Guild.Channels) != 7 || len(tpl.Guild.Roles) != 1 {
		t.Fatalf("unexpected template: %+v", tpl)
	}
	if p := tpl.Guild.Channels[1].ParentID; p == nil || p.Int() != 1 {
		t.Fatalf("parent id not read: %v", p)
	}
	if _, err := c.Fetch(ctx, "hgM48av5Q69A"); err != nil || hits.Load() != 1 {
		t.Fatalf("second fetch should come from the cache (hits %d, err %v)", hits.Load(), err)
	}
	if _, err := c.Fetch(ctx, "nosuchcode"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown code: %v", err)
	}
	if _, err := c.Fetch(ctx, "broken"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("server error: %v", err)
	}
	if _, err := c.Fetch(ctx, "moved"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a redirect must not be followed: %v", err)
	}
	if _, err := c.Fetch(ctx, "../users"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("bad code reached the network: %v", err)
	}
}
