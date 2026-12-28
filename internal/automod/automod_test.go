package automod

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func words(entries ...string) Rule {
	return Rule{ID: "1", Name: "Words", Enabled: true, Kind: KindWords, Entries: entries, Action: ActionBlock}
}

func links(allowOnly bool, entries ...string) Rule {
	return Rule{ID: "2", Name: "Links", Enabled: true, Kind: KindLinks, AllowOnly: allowOnly, Entries: entries, Action: ActionBlock}
}

func set(t *testing.T, rules ...Rule) *Set {
	t.Helper()
	for i := range rules {
		if err := rules[i].Clean(); err != nil {
			t.Fatal(err)
		}
	}
	return Compile(rules)
}

func TestWords(t *testing.T) {
	s := set(t, words("darn", "heck*", "*blast*", "buy now", "c++", "🍆", "死ね", "болван", "Crème", "hello"))
	for _, c := range []struct{ text, found string }{
		{"well darn it", "darn"}, {"DARN!", "darn"}, {"darning needles", ""}, {"undarn", ""},
		{"hecking good", "heck*"}, {"what the heck", "heck*"}, {"check this", ""},
		{"sandblasted", "*blast*"},
		{"Buy   NOW please", "buy now"}, {"buy-now", "buy now"}, {"buy it now", ""},
		{"d4rn", "darn"}, {"d@rn", "darn"}, {"dаrn", "darn"} /* Cyrillic a */, {"ｄａｒｎ", "darn"}, {"dárn", "darn"},
		{"d.a.r.n", "darn"}, {"d a r n you", "darn"}, {"d​arn", "darn"}, {"daaaarn", "darn"}, {"d**ar**n", "darn"}, {"d||arn||", "darn"},
		{"he11o", "hello"}, {"helllllo", "hello"}, {"hel1o!", "hello"},
		{"I like C++ a lot", "c++"}, {"grade c", ""}, {"🍆🍆", "🍆"}, {"おまえ死ねよ", "死ね"},
		{"ну ты и БОЛВАН", "болван"}, {"creme brulee", "Crème"},
		{"see https://example.com/blasted", ""}, {"see https://example.com/darn", "darn"},
		{"4 2 7 1", ""}, {"a b c", ""}, {"", ""},
	} {
		got := ""
		if h := s.Check(Input{Text: c.text}); h != nil {
			got = h.Found
		}
		if got != c.found {
			t.Errorf("%q: found %q, want %q", c.text, got, c.found)
		}
	}
	if h := set(t, words("1488")).Check(Input{Text: "since 1488."}); h == nil {
		t.Error("a number is a word too")
	}
	if h := set(t, words("ass")).Check(Input{Text: "room 455, class, pass"}); h != nil {
		t.Error("digits alone are not letters")
	}
}

func TestLinks(t *testing.T) {
	block := set(t, links(false, "https://www.evil.example/x", "*.bad.test", "münchen.example"))
	for text, want := range map[string]string{
		"https://evil.example": "evil.example", "go to HTTPS://sub.Evil.Example/a?b#c": "evil.example",
		"https://notevil.example": "", "https://evil.example.org": "", "evil.example": "evil.example", "me@evil.example": "",
		"(https://bad.test)": "bad.test", "https://good.test@bad.test/": "bad.test", `https://bad.test\@good.test`: "bad.test",
		"https://bad.test:8443/x": "bad.test", "https://bad%2Etest/": "bad.test", "https://MÜNCHEN.example/": "xn--mnchen-3ya.example",
		"http://xn--mnchen-3ya.example": "xn--mnchen-3ya.example", "https://ｂａｄ.test": "bad.test", "[x](https://bad.test)": "bad.test", "bad test": "",
	} {
		got := ""
		if h := block.Check(Input{Text: text}); h != nil {
			got = h.Found
		}
		if got != want {
			t.Errorf("block, %q: found %q, want %q", text, got, want)
		}
	}
	allow := set(t, links(true, "good.test"))
	for text, broken := range map[string]bool{
		"no links": false, "https://good.test/a": false, "https://x.good.test": false, "https://other.test": true,
		"https://good.test@other.test": true, "https://own.test/invite/x": false, "e.g. this": false, "https://": false, "https://%%%/": true,
		"https://good.test and https://other.test": true, "https://xown.test": true,
	} {
		if h := allow.Check(Input{Text: text, Own: []string{"own.test"}}); (h != nil) != broken {
			t.Errorf("allow, %q: %v", text, h)
		}
	}
	if set(t, links(true)).Check(Input{Text: "https://a.test"}) == nil {
		t.Error("an empty list allows no link")
	}
}

func TestCheckChoosesAndExempts(t *testing.T) {
	warn, out := words("darn"), words("darn", "heck")
	warn.Action, out.Action, out.Timeout, out.ExemptRoles, out.ExemptRooms = ActionWarn, ActionTimeout, 60, []string{"7"}, []string{"tag"}
	off := words("fine")
	off.Enabled = false
	s := set(t, warn, out, off)
	action := func(in Input) string {
		if h := s.Check(in); h != nil {
			return h.Rule.Action
		}
		return ""
	}
	for _, c := range []struct {
		in   Input
		want string
	}{
		{Input{Text: "darn"}, ActionTimeout}, {Input{Text: "darn", Roles: []string{"5", "7"}}, ActionWarn},
		{Input{Text: "heck", Rooms: []string{"x", "tag"}}, ""}, {Input{Text: "fine"}, ""},
	} {
		if got := action(c.in); got != c.want {
			t.Errorf("%+v: %q, want %q", c.in, got, c.want)
		}
	}
	if (&Hit{Rule: &warn}).Refuses() || !(&Hit{Rule: &out}).Refuses() || (*Hit)(nil).Refuses() {
		t.Error("only a warning lets a message through")
	}
}

func TestClean(t *testing.T) {
	r := words(" Darn ", "darn", "Darn", "", "heck*", "f*ck")
	if err := r.Clean(); err != nil || strings.Join(r.Entries, "|") != "Darn|heck*|f*ck" {
		t.Fatalf("%q %v", r.Entries, err)
	}
	many := make([]string, MaxEntries+1)
	for i := range many {
		many[i] = "w" + strings.Repeat("x", i%50) + string(rune('a'+i/50))
	}
	for name, bad := range map[string]Rule{
		"no name":       {Kind: KindWords, Entries: []string{"a b"}, Action: ActionBlock},
		"no entries":    words(),
		"everything":    words("***"),
		"nearly":        words("*a*"),
		"a sign":        words("!"),
		"a star inside": words("free *coins"),
		"a loose star":  words("heck *"),
		"nothing":       words("\u200b"),
		"too long":      words(strings.Repeat("a", 61)),
		"too many":      words(many...),
		"not a domain":  links(false, "evil"),
		"a mail":        links(false, "a@evil.test"),
		"kind":          {Name: "x", Kind: "images", Entries: []string{"a"}, Action: ActionBlock},
		"action":        {Name: "x", Kind: KindWords, Entries: []string{"ab"}, Action: "ban"},
		"timeout":       {Name: "x", Kind: KindWords, Entries: []string{"ab"}, Action: ActionTimeout, Timeout: 5},
	} {
		if err := bad.Clean(); !errors.Is(err, ErrInvalidRule) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The largest rules against the longest message: a send must not wait for it.
func TestCheckIsQuick(t *testing.T) {
	var rules []Rule
	for range MaxRules {
		r := words()
		for i := range MaxEntries {
			r.Entries = append(r.Entries, "*q"+string(rune('a'+i%26))+string(rune('a'+i/26))+"z*")
		}
		rules = append(rules, r)
	}
	s := set(t, rules...)
	msg := strings.Repeat("h3llo wooorld a.b.c ", 200)
	start := time.Now()
	for range 5 {
		s.Check(Input{Text: msg})
	}
	if took := time.Since(start) / 5; took > 250*time.Millisecond {
		t.Errorf("%v for one message", took)
	} else {
		t.Log(took)
	}
}
