package applications

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// What people are shown about a bot before they add it. It has two halves that clients keep
// apart: facts its home instance knows, and what its developer says, which nothing here checks.

const (
	MaxStores     = 500
	MaxPrivacyURL = 300
)

var ErrInvalidDisclosure = errors.New("say what is stored in at most 500 characters, with an http(s) link to the privacy policy")

// Disclosure is the developer's own account of the bot.
type Disclosure struct {
	ReadsMessages bool `json:"reads_messages"` // beyond commands and mentions
	UsesVoice     bool `json:"uses_voice"`
	SendsPMs      bool `json:"sends_pms"`
	// Stores is what it keeps, and for how long.
	Stores     string `json:"stores,omitempty"`
	PrivacyURL string `json:"privacy_url,omitempty"`
	// ShowOwner names the developer's account. Off unless they turn it on.
	ShowOwner bool `json:"show_owner,omitempty"`
}

// Clean trims a disclosure, or says it is not valid.
func (d *Disclosure) Clean() error {
	d.Stores = strings.TrimSpace(strings.ToValidUTF8(d.Stores, ""))
	d.PrivacyURL = strings.TrimSpace(d.PrivacyURL)
	if utf8.RuneCountInString(d.Stores) > MaxStores || len(d.PrivacyURL) > MaxPrivacyURL {
		return ErrInvalidDisclosure
	}
	if d.PrivacyURL != "" {
		u, err := url.Parse(d.PrivacyURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			return ErrInvalidDisclosure
		}
	}
	return nil
}

// Disclosure is what the developer said, nil when they have said nothing.
func (a *Application) Disclosure() *Disclosure {
	if a.DisclosureJSON == "" {
		return nil
	}
	var d Disclosure
	if json.Unmarshal([]byte(a.DisclosureJSON), &d) != nil {
		return nil
	}
	return &d
}

// About is what anyone may know of a public bot.
type About struct {
	CreatedAt time.Time `json:"created_at"`
	// ChangedAt is when what it asks for, or what its developer says, last changed.
	ChangedAt *time.Time `json:"changed_at,omitempty"`
	// Spaces is a floor from spaceBuckets, not the number.
	Spaces int `json:"spaces"`
	// Owner is the developer's username at the bot's home, when they show it.
	Owner string      `json:"owner,omitempty"`
	Says  *Disclosure `json:"says,omitempty"`
}

var spaceBuckets = []int{10, 50, 100, 500, 1000, 5000, 10000}

// spaceBucket is the largest bucket n reaches; 0 is fewer than the first.
func spaceBucket(n int) int {
	out := 0
	for _, b := range spaceBuckets {
		if n >= b {
			out = b
		}
	}
	return out
}

// Accounts is what AboutOf reads people from (auth.UserRepository).
type Accounts interface {
	GetByID(ctx context.Context, id int64) (*auth.User, error)
}

// AboutOf describes an application of this instance; bot is its bot account.
func AboutOf(ctx context.Context, users Accounts, a *Application, bot *auth.User) *About {
	out := &About{CreatedAt: a.CreatedAt, ChangedAt: a.AsksChangedAt, Says: a.Disclosure()}
	if bot != nil {
		out.Spaces = spaceBucket(len(bot.Spaces))
	}
	if out.Says != nil && out.Says.ShowOwner {
		if u, err := users.GetByID(ctx, a.OwnerID); err == nil && u != nil && !u.IsDeleted() {
			out.Owner = u.Username
		}
	}
	return out
}

// CleanRemoteAbout holds what another instance says about its bot to this one's limits. Words
// that do not fit are dropped, not the whole answer.
func CleanRemoteAbout(a *About) *About {
	if a == nil {
		return nil
	}
	out := *a
	out.Spaces = spaceBucket(a.Spaces)
	if r := []rune(strings.TrimSpace(strings.ToValidUTF8(a.Owner, ""))); len(r) <= 64 {
		out.Owner = string(r)
	} else {
		out.Owner = ""
	}
	if a.Says != nil {
		says := *a.Says
		if says.Clean() != nil {
			says.Stores, says.PrivacyURL = "", ""
		}
		out.Says = &says
	}
	return &out
}
