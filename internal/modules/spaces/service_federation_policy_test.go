package spaces

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/modules/auth"
)

func TestAdmits(t *testing.T) {
	for _, tc := range []struct {
		policy int
		domain string
		want   bool
	}{
		{FederationAnyone, "b.example", true},
		{FederationLocalOnly, "", true},
		{FederationLocalOnly, "b.example", false},
		{FederationListed, "", true},
		{FederationListed, "b.example", true},
		{FederationListed, "B.Example", true},
		{FederationListed, "c.example", false},
		{FederationListed, "x.b.example", false},
		{9, "b.example", false},
		{9, "", true},
	} {
		sp := &Space{FederationPolicy: tc.policy, FederationInstances: []string{"b.example"}}
		if got := sp.Admits(tc.domain); got != tc.want {
			t.Errorf("policy %d, %q: %v", tc.policy, tc.domain, got)
		}
	}
}

func TestCleanInstances(t *testing.T) {
	got, err := CleanInstances([]string{" B.example ", "a.example", "b.example", "", "here.example", "c.example:8443"}, "here.example")
	if err != nil || !slices.Equal(got, []string{"a.example", "b.example", "c.example:8443"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, bad := range []string{"https://b.example", "b.example/x", "nova@b.example", "-b.example", "b example", strings.Repeat("a", 254)} {
		if _, err := CleanInstances([]string{bad}, ""); !errors.Is(err, ErrInvalidFederationList) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	many := make([]string, MaxFederationInstances+1)
	for i := range many {
		many[i] = strings.Repeat("a", i/26+1) + string(rune('a'+i%26)) + ".example"
	}
	if _, err := CleanInstances(many, ""); !errors.Is(err, ErrInvalidFederationList) {
		t.Errorf("too many: %v", err)
	}
}

func TestPatchFederationPolicy(t *testing.T) {
	p := func(n int) *int { return &n }
	l := func(d ...string) *[]string { return &d }
	for _, tc := range []struct {
		name     string
		was      Space
		in       PatchSpaceInput
		want     error
		policy   any
		list     any
		noChange bool
	}{
		{name: "local only", in: PatchSpaceInput{FederationPolicy: p(1)}, policy: 1},
		{name: "a list", in: PatchSpaceInput{FederationPolicy: p(2), FederationInstances: l("b.example")}, policy: 2, list: []string{"b.example"}},
		{name: "a list with nothing on it", in: PatchSpaceInput{FederationPolicy: p(2)}, want: ErrInvalidFederationList},
		{name: "a list of only this instance", in: PatchSpaceInput{FederationPolicy: p(2), FederationInstances: l("")}, want: ErrInvalidFederationList},
		{name: "a list nobody would read", in: PatchSpaceInput{FederationInstances: l("b.example")}, want: ErrFederationListWithoutUse},
		{name: "unknown", in: PatchSpaceInput{FederationPolicy: p(3)}, want: ErrInvalidFederationPolicy},
		{name: "another list", was: Space{FederationPolicy: 2, FederationInstances: []string{"b.example"}}, in: PatchSpaceInput{FederationInstances: l("c.example")}, list: []string{"c.example"}},
		{name: "open again drops the list", was: Space{FederationPolicy: 2, FederationInstances: []string{"b.example"}}, in: PatchSpaceInput{FederationPolicy: p(0)}, policy: 0, list: []string(nil)},
		{name: "the same", was: Space{FederationPolicy: 2, FederationInstances: []string{"b.example"}}, in: PatchSpaceInput{FederationPolicy: p(2), FederationInstances: l("B.example")}, noChange: true},
	} {
		s, _ := noteWorld()
		set, changes := map[string]any{}, map[string]change{}
		err := s.patchFederationPolicy(&tc.was, &tc.in, set, changes)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if tc.want != nil || tc.noChange {
			if len(set) != 0 || len(changes) != 0 {
				t.Errorf("%s: wrote %v", tc.name, set)
			}
			continue
		}
		if set["federation_policy"] != tc.policy {
			t.Errorf("%s: policy %v", tc.name, set["federation_policy"])
		}
		if tc.list != nil {
			if got, ok := set["federation_instances"].([]string); !ok || !slices.Equal(got, tc.list.([]string)) {
				t.Errorf("%s: list %v", tc.name, set["federation_instances"])
			}
		}
	}
}

type policyRepo struct {
	*trustRepo
	banned map[int64]bool
	joined []int64
}

func (r *policyRepo) GetBan(_ context.Context, _, userID int64) (*SpaceBan, error) {
	if r.banned[userID] {
		return &SpaceBan{UserID: userID}, nil
	}
	return nil, nil
}

func TestAdmitsOnEveryWayIn(t *testing.T) {
	ctx := context.Background()
	s, trust, _ := trustWorld()
	r := &policyRepo{trustRepo: trust, banned: map[int64]bool{}}
	const here, there, bot = 60, 61, 62
	remote := int64(9)
	users := map[int64]*auth.User{
		noOwner: {ID: noOwner}, here: {ID: here},
		there: {ID: there, HomeDomain: "b.example", RemoteID: &remote},
		bot:   {ID: bot, HomeDomain: "b.example", RemoteID: &remote, Bot: true},
	}
	s = NewService(r, noRooms{}, &profileUsers{users: users}, nil, s.cfg)
	sp := r.spaces[apSpace]
	for _, policy := range []int{FederationLocalOnly, FederationListed} {
		sp.FederationPolicy, sp.FederationInstances = policy, []string{"c.example"}
		if _, err := s.JoinListed(ctx, there, apSpace); !errors.Is(err, ErrInstanceNotAdmitted) {
			t.Errorf("policy %d, Discover: %v", policy, err)
		}
		if _, err := s.AddMemberViaOAuth(ctx, noOwner, apSpace, there); !errors.Is(err, ErrInstanceNotAdmitted) {
			t.Errorf("policy %d, added by an application: %v", policy, err)
		}
		if _, err := s.installHere(ctx, noOwner, apSpace, users[bot], 0); !errors.Is(err, ErrInstanceNotAdmitted) {
			t.Errorf("policy %d, a bot: %v", policy, err)
		}
		if err := s.admits(ctx, sp, here); err != nil {
			t.Errorf("policy %d, from here: %v", policy, err)
		}
	}
	sp.FederationInstances = []string{"b.example"}
	if err := s.admits(ctx, sp, there); err != nil {
		t.Errorf("listed: %v", err)
	}
	r.banned[there] = true
	if err := s.admits(ctx, sp, there); !errors.Is(err, ErrBanned) {
		t.Errorf("listed but banned: %v", err)
	}
	if err := s.admits(ctx, sp, 999); !errors.Is(err, ErrInstanceNotAdmitted) {
		t.Errorf("nobody we know: %v", err)
	}
}

func TestRemoveOutsidersWhoMay(t *testing.T) {
	ctx := context.Background()
	s, r, _ := trustWorld()
	users := s.userRepo.(*profileUsers).users
	for _, uid := range []int64{noOwner, noSenior, noMod} {
		users[uid].HomeDomain, users[uid].RemoteID = "b.example", &uid
	}
	r.spaces[apSpace].FederationPolicy = FederationLocalOnly
	if _, err := s.RemoveOutsiders(ctx, noManager, apSpace); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("Manage Space alone: %v", err)
	}
	// The owner, a senior and the moderator doing it are all from elsewhere, and all stay.
	got, err := s.RemoveOutsiders(ctx, noMod, apSpace)
	if err != nil || *got != (OutsidersRemoved{Kept: 3}) {
		t.Errorf("%+v %v", got, err)
	}
	r.spaces[apSpace].FederationPolicy = FederationAnyone
	if got, err := s.RemoveOutsiders(ctx, noOwner, apSpace); err != nil || *got != (OutsidersRemoved{}) {
		t.Errorf("an open space: %+v %v", got, err)
	}
	if _, err := s.SpaceInstances(ctx, noMod, apSpace); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("counting without Manage Space: %v", err)
	}
	r.spaces[apSpace].FederationPolicy = FederationLocalOnly
	list, err := s.SpaceInstances(ctx, noManager, apSpace)
	if err != nil || len(list) != 2 || !list[0].Admitted || list[0].Members != 2 || list[0].Bots != 1 ||
		list[1] != (InstanceMembers{Domain: "b.example", Members: 3}) {
		t.Errorf("%+v %v", list, err)
	}
}
