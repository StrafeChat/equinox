package messages

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// ruleAuth is policyAuth that also hears of every broken rule.
type ruleAuth struct {
	*policyAuth
	hits    []string
	puppets []string
	until   time.Time
}

func (a *ruleAuth) AutomodHit(_ context.Context, _, _, _ int64, puppet string, hit *automod.Hit) time.Time {
	a.hits = append(a.hits, hit.Rule.Action+":"+hit.Found)
	a.puppets = append(a.puppets, puppet)
	if hit.Rule.Action == automod.ActionTimeout {
		return a.until
	}
	return time.Time{}
}

func rulesOf(rules ...automod.Rule) *automod.Set {
	for i := range rules {
		rules[i].Enabled = true
	}
	return automod.Compile(rules)
}

func words(action, notice string, entries ...string) automod.Rule {
	return automod.Rule{Kind: automod.KindWords, Entries: entries, Action: action, Notice: notice}
}

func newRuleWorld(set *automod.Set) (*embedWorld, *ruleAuth) {
	w := newEmbedWorld()
	w.policy.policy = &spaces.SendPolicy{Rules: set}
	a := &ruleAuth{policyAuth: w.policy, until: time.Now().Add(time.Hour)}
	w.svc.spaceAuth = a
	return w, a
}

func TestSpaceRulesOnSends(t *testing.T) {
	ctx := context.Background()
	w, a := newRuleWorld(rulesOf(words("warn", "Easy now.", "darn"), words("block", "", "spam"), words("timeout", "Out.", "slur")))
	send := func(text string) (*Message, error) {
		return w.svc.Create(ctx, alice, mirrorRoom, &CreateMessageInput{Plaintext: text})
	}

	m, err := send("hello there")
	if err != nil || m.AutomodWarning != nil || len(a.hits) != 0 {
		t.Fatalf("an ordinary message: %+v, %v, %v", m, err, a.hits)
	}
	// A warning goes out, and is said to the sender alone.
	m, err = send("d4rn it")
	if err != nil || m.AutomodWarning == nil || *m.AutomodWarning != (AutomodWarning{Rule: "words", Notice: "Easy now."}) {
		t.Fatalf("a warning: %+v, %v", m, err)
	}
	if w.repo.stored[m.ID].Plaintext != "d4rn it" {
		t.Error("not stored as written")
	}
	if _, shown := w.svc.MessageJSON(ctx, m, nil)["automod_warning"]; shown {
		t.Error("everyone is told of the warning")
	}
	// The rest is refused, by the strongest rule it breaks.
	stored := len(w.repo.stored)
	var aerr *AutomodError
	if _, err = send("darn spam"); !errors.As(err, &aerr) || aerr.Rule != AutomodRuleWords || !aerr.Until.IsZero() {
		t.Errorf("a blocked word: %v", err)
	}
	if _, err = send("spam, slur"); !errors.As(err, &aerr) || aerr.Notice != "Out." || !aerr.Until.Equal(a.until) {
		t.Errorf("a timeout: %+v", err)
	}
	if len(w.repo.stored) != stored {
		t.Error("a refused message was stored")
	}
	_, body, _ := HTTPError(err)
	if body["code"] != "automod_blocked" || body["rule"] != "words" || body["notice"] != "Out." || body["until"] != a.until.UTC().Format(time.RFC3339) {
		t.Errorf("refused with %v", body)
	}
	if got := len(a.hits); got != 3 || a.hits[0] != "warn:darn" || a.hits[1] != "block:spam" || a.hits[2] != "timeout:slur" {
		t.Errorf("hits %v", a.hits)
	}

	// A warned message another rule then refuses was never sent, so there is nothing to log.
	w.policy.policy.AutomodFlags = spaces.AutomodInviteLinks
	a.hits = nil
	if _, err := send("darn https://discord.gg/abcdef"); !errors.As(err, &aerr) || aerr.Rule != AutomodRuleInvite || len(a.hits) != 0 {
		t.Errorf("refused for its invite: %v, %v", err, a.hits)
	}
	// Moderators are held to none of it.
	w.auth.perms[alice] |= permissions.PermManageMessages
	if _, err := send("slur"); err != nil {
		t.Errorf("a moderator: %v", err)
	}
}

func TestSpaceRulesOnEditsEmbedsAndEncryption(t *testing.T) {
	ctx := context.Background()
	w, a := newRuleWorld(rulesOf(words("block", "", "spam"), words("warn", "", "darn"),
		automod.Rule{Kind: automod.KindLinks, Entries: []string{"bad.example"}, Action: "block"}))
	m, err := w.svc.Create(ctx, alice, mirrorRoom, &CreateMessageInput{Plaintext: "fine"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Edit(ctx, alice, mirrorRoom, m.ID, &EditMessageInput{Plaintext: "s p a m"}); !errors.Is(err, ErrAutomod) {
		t.Errorf("edited into it: %v", err)
	}
	if got := w.repo.stored[m.ID].Plaintext; got != "fine" {
		t.Errorf("now says %q", got)
	}
	if e, err := w.svc.Edit(ctx, alice, mirrorRoom, m.ID, &EditMessageInput{Plaintext: "darn"}); err != nil || e.AutomodWarning == nil {
		t.Errorf("edited into a warning: %+v, %v", e, err)
	}
	// A bot's embeds are read like its text.
	var aerr *AutomodError
	_, err = w.svc.Create(ctx, embedBot, mirrorRoom, &CreateMessageInput{Embeds: embedsIn(Embed{Title: "x", URL: "https://a.bad.example/"})})
	if !errors.As(err, &aerr) || aerr.Rule != AutomodRuleLinks {
		t.Errorf("in an embed: %v", err)
	}
	// What the server cannot read it does not judge.
	on := true
	w.rooms.room.E2EEEnabled = &on
	a.hits = nil
	if _, err := w.svc.Create(ctx, alice, mirrorRoom, &CreateMessageInput{Ciphertext: "c3BhbQ=="}); err != nil || len(a.hits) != 0 {
		t.Errorf("encrypted: %v, %v", err, a.hits)
	}
}

func TestSpaceRuleExemptions(t *testing.T) {
	parent, space := int64(4242), int64(mirrorSpace)
	rule := words("block", "", "spam")
	rule.ExemptRooms = []string{spaces.RoomTag(id.Format(parent))}
	rule.ExemptRoles = []string{"77"}
	w, _ := newRuleWorld(rulesOf(rule))
	hit := func(room *rooms.Room, roles ...int64) bool {
		p := *w.policy.policy
		p.RoleIDs = roles
		return w.svc.automodHit(room, &p, "spam") != nil
	}
	if !hit(&rooms.Room{ID: 1, SpaceID: &space, Type: rooms.TypeSpaceText, ParentID: &parent}) {
		t.Error("a room in an exempt room's section is not a thread of it")
	}
	if hit(&rooms.Room{ID: 1, SpaceID: &space, Type: rooms.TypeThread, ParentID: &parent}) || hit(&rooms.Room{ID: parent, SpaceID: &space, Type: rooms.TypeSpaceText}) {
		t.Error("the exempt room or its thread is judged")
	}
	if hit(&rooms.Room{ID: 1, SpaceID: &space, Type: rooms.TypeSpaceText}, 5, 77) {
		t.Error("an exempt role is judged")
	}
}

func TestPuppetsKeepToTheSpaceRules(t *testing.T) {
	w := newBrWorld(nil)
	w.auth.policy = spaces.SendPolicy{Rules: rulesOf(words("timeout", "", "slur"), words("warn", "", "darn"))}
	a := &ruleAuth{policyAuth: &policyAuth{fakeAuth: w.auth.fakeAuth, policy: &w.auth.policy}, until: time.Time{}}
	w.svc.spaceAuth = a
	in := BridgeSend{BridgeID: bridgeID, DriverID: driver, RoomID: mirrorRoom, PuppetID: puppetOne, MessageID: 1, Content: "slur",
		Masquerade: Masquerade{Name: "Alice", Platform: "discord"}}
	if _, err := w.svc.CreateFromBridge(t.Context(), &in); !errors.Is(err, ErrAutomod) {
		t.Errorf("a slur: %v", err)
	}
	if len(a.puppets) != 1 || a.puppets[0] != "Alice" {
		t.Errorf("logged for %v", a.puppets)
	}
	in.MessageID, in.Content = 2, "darn"
	if _, err := w.svc.CreateFromBridge(t.Context(), &in); err != nil || len(a.hits) != 1 {
		t.Errorf("a warning: %v, %v", err, a.hits)
	}
}
