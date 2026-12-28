package spaces

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type automodRepo struct {
	*timeoutRepo
	rules []automod.Rule
	rev   int64
	// race writes before the next PutAutomodRules does.
	race  func()
	reads int
}

func (r *automodRepo) GetAutomodRules(context.Context, int64) ([]automod.Rule, int64, error) {
	r.reads++
	return slices.Clone(r.rules), r.rev, nil
}

func (r *automodRepo) PutAutomodRules(_ context.Context, _, was, rev int64, rules []automod.Rule) (bool, error) {
	if f := r.race; f != nil {
		r.race = nil
		f()
	}
	if was != r.rev {
		return false, nil
	}
	r.rules, r.rev = rules, rev
	return true, nil
}

func (r *automodRepo) UpdateSpaceFields(_ context.Context, spaceID int64, set map[string]interface{}) error {
	r.spaces[spaceID].AutomodRulesRev = set["automod_rules_rev"].(int64)
	return nil
}

const amManager int64 = 6

func automodWorld() (*Service, *automodRepo) {
	_, tr := timeoutWorld()
	const managerRole int64 = 210
	tr.roles[toSpace][managerRole] = SpaceRole{SpaceID: toSpace, ID: managerRole, Position: 1, Permissions: permissions.PermManageSpace}
	tr.members[toSpace][amManager] = &SpaceMember{SpaceID: toSpace, UserID: amManager, RoleIDs: []int64{managerRole}, JoinedAt: time.Now()}
	r := &automodRepo{timeoutRepo: tr}
	return NewService(r, noRooms{}, nil, nil, &config.Config{}), r
}

func wordRule(action string, entries ...string) automod.Rule {
	r := automod.Rule{Name: "No " + entries[0], Enabled: true, Kind: automod.KindWords, Entries: entries, Action: action}
	if action == automod.ActionTimeout {
		r.Timeout = 600
	}
	return r
}

func TestAutomodRulesAreTheManagers(t *testing.T) {
	ctx := context.Background()
	s, r := automodWorld()
	if _, err := s.AutomodRules(ctx, toMod, toSpace); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("read without Manage Space: %v", err)
	}
	if _, err := s.PutAutomodRule(ctx, toMod, toSpace, wordRule("block", "spam")); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("written without it: %v", err)
	}
	// A rule does not do for someone what they may not do.
	if _, err := s.PutAutomodRule(ctx, amManager, toSpace, wordRule("timeout", "spam")); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("a timeout without Time Out Members: %v", err)
	}
	var bad *automod.RuleError
	if _, err := s.PutAutomodRule(ctx, amManager, toSpace, automod.Rule{Name: "x", Kind: "words", Action: "block"}); !errors.As(err, &bad) {
		t.Errorf("an empty rule: %v", err)
	}

	made, err := s.PutAutomodRule(ctx, toOwner, toSpace, wordRule("timeout", "spam"))
	if err != nil || made.ID == "" || r.spaces[toSpace].AutomodRulesRev != r.rev || r.rev == 0 {
		t.Fatalf("made %+v, %v", made, err)
	}
	// Someone without Time Out Members may still change what else the rule says.
	next := *made
	next.Entries = []string{"spam", "eggs"}
	if _, err := s.PutAutomodRule(ctx, amManager, toSpace, next); err != nil {
		t.Errorf("adding a word: %v", err)
	}
	next.Timeout = 3600
	if _, err := s.PutAutomodRule(ctx, amManager, toSpace, next); !errors.Is(err, ErrMissingPerm) {
		t.Errorf("a longer timeout: %v", err)
	}
	next.ID = "1"
	if _, err := s.PutAutomodRule(ctx, toOwner, toSpace, next); !errors.Is(err, ErrAutomodRuleNotFound) {
		t.Errorf("a rule that is not there: %v", err)
	}
	for _, a := range r.audits {
		if strings.Contains(a.Changes, "spam\"]") || strings.Contains(a.Changes, "eggs") {
			t.Errorf("the log lists the words: %s", a.Changes)
		}
	}
	if err := s.DeleteAutomodRule(ctx, amManager, toSpace, made.ID); err != nil || len(r.rules) != 0 {
		t.Errorf("deleted: %v, left %v", err, r.rules)
	}
	want := []string{AuditAutomodRuleCreate, AuditAutomodRuleUpdate, AuditAutomodRuleDelete}
	if len(r.audits) != len(want) {
		t.Fatalf("audits %+v", r.audits)
	}
	for i, a := range r.audits {
		if a.ActionType != want[i] || !strings.Contains(a.Changes, "No spam") {
			t.Errorf("audit %d = %+v", i, a)
		}
	}
	for i := range automod.MaxRules {
		if _, err := s.PutAutomodRule(ctx, toOwner, toSpace, wordRule("block", "w"+strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PutAutomodRule(ctx, toOwner, toSpace, wordRule("block", "more")); !errors.Is(err, ErrTooManyAutomodRules) {
		t.Errorf("one too many: %v", err)
	}
}

func TestAutomodRulesWrittenAtOnce(t *testing.T) {
	ctx := context.Background()
	s, r := automodWorld()
	r.race = func() { r.rules, r.rev = []automod.Rule{{ID: "9", Name: "theirs"}}, 5 }
	if _, err := s.PutAutomodRule(ctx, toOwner, toSpace, wordRule("block", "spam")); err != nil {
		t.Fatal(err)
	}
	if len(r.rules) != 2 || r.rules[0].ID != "9" || r.rules[1].ID == "" || len(r.audits) != 1 {
		t.Errorf("rules %+v", r.rules)
	}
}

func TestAutomodExemptionsAreTheSpaces(t *testing.T) {
	s, r := automodWorld()
	rule := wordRule("block", "spam")
	rule.ExemptRoles = []string{strconv.FormatInt(toModRole, 10), strconv.FormatInt(toEveryone, 10), "999", "x"}
	rule.ExemptRooms = []string{RoomTag("4444")}
	got, err := s.PutAutomodRule(context.Background(), toOwner, toSpace, rule)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.ExemptRoles, []string{strconv.FormatInt(toModRole, 10)}) || len(got.ExemptRooms) != 0 || len(r.rules) != 1 {
		t.Errorf("exempts %v and %v", got.ExemptRoles, got.ExemptRooms)
	}
}

func TestSendPolicyReadsRulesOnceARevision(t *testing.T) {
	ctx := context.Background()
	s, r := automodWorld()
	policy := func() *SendPolicy {
		t.Helper()
		p, err := s.SendPolicy(ctx, toSpace, toMod)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := policy(); p.Enforced() || r.reads != 0 {
		t.Errorf("without rules: %+v after %d reads", p, r.reads)
	}
	if _, err := s.PutAutomodRule(ctx, toOwner, toSpace, wordRule("block", "spam")); err != nil {
		t.Fatal(err)
	}
	r.reads = 0
	policy()
	p := policy()
	if !p.Enforced() || p.Rules.Check(automod.Input{Text: "spam"}) == nil || !slices.Equal(p.RoleIDs, []int64{toModRole}) || r.reads != 1 {
		t.Errorf("policy %+v after %d reads", p, r.reads)
	}
	// Rules not yet of the space's rev are used, and read again until they are.
	r.spaces[toSpace].AutomodRulesRev++
	policy()
	policy()
	if r.reads != 3 {
		t.Errorf("%d reads", r.reads)
	}
	if err := s.DeleteAutomodRule(ctx, toOwner, toSpace, r.rules[0].ID); err != nil {
		t.Fatal(err)
	}
	if policy().Enforced() {
		t.Error("still enforced with the last rule gone")
	}
}

func TestAutomodHit(t *testing.T) {
	ctx := context.Background()
	s, r := automodWorld()
	rdb, _ := redistest.New()
	s.redis = rdb
	hit := func(action string) *automod.Hit {
		rule := wordRule(action, "spam")
		rule.ID = action
		return &automod.Hit{Rule: &rule, Found: "spam"}
	}
	for range 3 {
		if until := s.AutomodHit(ctx, toSpace, 50, toPlain, "", hit("block")); !until.IsZero() {
			t.Error("timed out by a block")
		}
	}
	if len(r.audits) != 1 || r.audits[0].ActionType != AuditAutomodBlock || r.audits[0].UserID != 0 || r.audits[0].TargetID != "3" ||
		!strings.Contains(r.audits[0].Changes, `"room_id"`) || !strings.Contains(r.audits[0].Changes, "No spam") {
		t.Fatalf("audits %+v", r.audits)
	}
	s.AutomodHit(ctx, toSpace, 50, toPlain, "", hit("warn"))
	until := s.AutomodHit(ctx, toSpace, 50, toPlain, "", hit("timeout"))
	if left := time.Until(until); left > 10*time.Minute || left < 9*time.Minute || r.rows[toPlain].ByID != 0 || r.rows[toPlain].Reason != "No spam" {
		t.Errorf("until %v, row %+v", until, r.rows[toPlain])
	}
	if out, _ := s.IsTimedOut(ctx, toSpace, toPlain); !out {
		t.Error("not timed out")
	}
	if len(r.audits) != 3 || r.audits[1].ActionType != AuditAutomodWarn || r.audits[2].ActionType != AuditAutomodTimeout {
		t.Errorf("audits %+v", r.audits)
	}
	// A longer timeout somebody gave is not cut short.
	long := time.Now().Add(24 * time.Hour)
	r.rows[toPlain] = Timeout{SpaceID: toSpace, UserID: toPlain, Until: long, ByID: toMod}
	if got := s.AutomodHit(ctx, toSpace, 50, toPlain, "", hit("timeout")); !got.Equal(long) || r.rows[toPlain].ByID != toMod {
		t.Errorf("shortened to %v", got)
	}
	// A bridged person has no account to time out, so it is only logged by name.
	if got := s.AutomodHit(ctx, toSpace, 50, 777, "Alice", hit("timeout")); !got.IsZero() || len(r.rows) != 1 {
		t.Errorf("a puppet: %v, %v", got, r.rows)
	}
	if a := r.audits[len(r.audits)-1]; a.ActionType != AuditAutomodBlock || a.TargetID != "" || !strings.Contains(a.Changes, "Alice") {
		t.Errorf("logged as %+v", a)
	}
}
