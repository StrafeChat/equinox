package applications

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type oneOwner struct{ u *auth.User }

func (o oneOwner) GetByID(context.Context, int64) (*auth.User, error) { return o.u, nil }

func TestDisclosureClean(t *testing.T) {
	ok := Disclosure{Stores: "  settings, 30 days ", PrivacyURL: " https://bot.example/privacy "}
	if err := ok.Clean(); err != nil || ok.Stores != "settings, 30 days" || ok.PrivacyURL != "https://bot.example/privacy" {
		t.Errorf("%+v %v", ok, err)
	}
	for _, bad := range []Disclosure{
		{Stores: strings.Repeat("é", MaxStores+1)},
		{PrivacyURL: "javascript:alert(1)"}, {PrivacyURL: "https://"}, {PrivacyURL: "/privacy"},
		{PrivacyURL: "https://user:pw@bot.example/"}, {PrivacyURL: "https://bot.example/" + strings.Repeat("a", MaxPrivacyURL)},
	} {
		if bad.Clean() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestAboutSaysNoMoreThanItShould(t *testing.T) {
	for n, want := range map[int]int{0: 0, 9: 0, 10: 10, 49: 10, 120: 100, 99999: 10000} {
		if got := spaceBucket(n); got != want {
			t.Errorf("spaceBucket(%d) = %d, want %d", n, got, want)
		}
	}
	owner := oneOwner{&auth.User{ID: 2, Username: "dev"}}
	bot := &auth.User{ID: 1, Bot: true, Spaces: make([]int64, 57)}
	app := &Application{ID: 1, OwnerID: 2, CreatedAt: time.Now(), DisclosureJSON: `{"reads_messages":true}`}
	a := AboutOf(context.Background(), owner, app, bot)
	if a.Owner != "" || a.Spaces != 50 || a.Says == nil || !a.Says.ReadsMessages {
		t.Errorf("%+v", a)
	}
	app.DisclosureJSON = `{"show_owner":true}`
	if a := AboutOf(context.Background(), owner, app, bot); a.Owner != "dev" {
		t.Errorf("owner %q", a.Owner)
	}
}

func TestCleanRemoteAbout(t *testing.T) {
	in := &About{Spaces: 123456, Owner: strings.Repeat("x", 65), Says: &Disclosure{UsesVoice: true, Stores: "s", PrivacyURL: "javascript:x"}}
	got := CleanRemoteAbout(in)
	if got.Spaces != 10000 || got.Owner != "" || !got.Says.UsesVoice || got.Says.PrivacyURL != "" {
		t.Errorf("%+v %+v", got, got.Says)
	}
	if in.Says.PrivacyURL == "" || CleanRemoteAbout(nil) != nil {
		t.Error("the input was changed, or nil was not nil")
	}
}
