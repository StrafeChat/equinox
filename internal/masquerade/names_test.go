package masquerade

import (
	"errors"
	"testing"
)

func reason(err error) string {
	var ne *NameError
	if errors.As(err, &ne) {
		return ne.Reason
	}
	return ""
}

func TestSkeletonFoldsLookalikes(t *testing.T) {
	for _, name := range []string{"Admin", "ＡＤＭＩＮ", "a​dmin", "ad́min", "  admin  ", "a‮dmin"} {
		if got := Skeleton(name); got != "admin" {
			t.Errorf("Skeleton(%q) = %q", name, got)
		}
	}
	if Skeleton("Deleted   User") != "deleted user" {
		t.Error("inner whitespace not collapsed")
	}
}

func TestCheck(t *testing.T) {
	rules := Rules{MaxRunes: 80, Reserved: []string{"Strafe Official"}, Staff: []string{"sam", "Sam the Mod"}, Roles: []string{"Moderators"}}
	cases := []struct {
		name, want, reason string
	}{
		{"CI", "CI", ""},
		{"  Build   bot ", "Build bot", ""},
		{"", "", ReasonEmpty},
		{"​​", "", ReasonEmpty},
		{"line\nbreak", "", ReasonCharacters},
		{"tab\there", "", ReasonCharacters},
		{"Strafe", "", ReasonReserved},
		{"EVERYONE", "", ReasonReserved},
		{"@here", "", ReasonReserved},
		{"strafe official", "", ReasonReserved},
		{"Ｓａｍ", "", ReasonStaff},
		{"sam the mod", "", ReasonStaff},
		{"moderators", "", ReasonRole},
		{"Alice", "Alice", ""}, // an ordinary member's name is allowed
	}
	for _, tc := range cases {
		got, err := Check(tc.name, rules)
		if reason(err) != tc.reason || got != tc.want {
			t.Errorf("Check(%q) = %q, %v; want %q, reason %q", tc.name, got, err, tc.want, tc.reason)
		}
	}
	long := ""
	for range 81 {
		long += "x"
	}
	if _, err := Check(long, rules); reason(err) != ReasonLength {
		t.Errorf("81 runes: %v", err)
	}
}

// A bidi override reorders what follows it: "‮nimda" renders as "admin" while its
// skeleton is "nimda", so the reserved list never sees it. Embedding, override and isolate
// controls are refused outright (a name has no use for them).
func TestCheckRefusesBidiControls(t *testing.T) {
	rules := Rules{MaxRunes: 80, Staff: []string{"sam"}}
	for _, name := range []string{"‮nimda", "‭sam", "x‪y", "x‫y", "x‬y", "⁦sam⁩", "⁧x", "⁨x"} {
		if _, err := Check(name, rules); reason(err) != ReasonCharacters {
			t.Errorf("Check(%q) = %v, want reason %q", name, err, ReasonCharacters)
		}
	}
	// Right-to-left names themselves are fine.
	for _, name := range []string{"محمد", "דוד", "Иван"} {
		if got, err := Check(name, rules); err != nil || got != name {
			t.Errorf("Check(%q) = %q, %v", name, got, err)
		}
	}
}

// Letters of another script that look like Latin ones (Cyrillic а, Greek Α) and precomposed
// accents fold to the Latin letter, so they cannot pass for a reserved, staff or role name.
func TestSkeletonFoldsConfusables(t *testing.T) {
	for _, name := range []string{
		"аdmin", // Cyrillic а
		"ΑDMIN", // Greek Α
		"ADMІN", // Cyrillic І
		"Ádmin", // precomposed Á
		"аԁmіn", // Cyrillic а, ԁ, і
		"АDMIN", // Cyrillic А
	} {
		if got := Skeleton(name); got != "admin" {
			t.Errorf("Skeleton(%q) = %q, want admin", name, got)
		}
	}
	rules := Rules{MaxRunes: 80, Staff: []string{"Sam"}, Roles: []string{"Moderators"}}
	if _, err := Check("Ѕаm", rules); reason(err) != ReasonStaff { // Cyrillic Ѕ, а
		t.Errorf("Cyrillic Sam: %v, want staff", err)
	}
	if _, err := Check("Mоderatοrs", rules); reason(err) != ReasonRole { // Cyrillic о, Greek ο
		t.Errorf("lookalike role: %v, want role", err)
	}
	if _, err := Check("Ѕystem", rules); reason(err) != ReasonReserved {
		t.Errorf("Cyrillic System: %v, want reserved", err)
	}
}
