package discover

import (
	"errors"
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/themecss"
)

func TestCleanTheme(t *testing.T) {
	ok := ThemeInput{Name: " Night ", Appearance: "dark", Colors: map[string]string{"bgPrimary": "#ABC", "textNormal": "#eeeeee"}, CSS: " .x{color:red} "}
	th, _, _, err := cleanTheme(ok)
	if err != nil {
		t.Fatalf("valid theme refused: %v", err)
	}
	if th.Name != "Night" || th.Colors["bgPrimary"] != "#aabbcc" || th.CSS != ".x{color:red}" {
		t.Fatalf("not normalized: %+v", th)
	}

	bad := []ThemeInput{
		{Name: "", Appearance: "dark", Colors: ok.Colors},
		{Name: strings.Repeat("x", MaxThemeName+1), Appearance: "dark", Colors: ok.Colors},
		{Name: "a\nb", Appearance: "dark", Colors: ok.Colors},
		{Name: "x", Appearance: "sepia", Colors: ok.Colors},
		{Name: "x", Appearance: "dark"},
		{Name: "x", Appearance: "dark", Colors: map[string]string{"bg-primary": "#000000"}},
		{Name: "x", Appearance: "dark", Colors: map[string]string{"bg": "red"}},
		{Name: "x", Appearance: "dark", Colors: map[string]string{"bg": "#00000080"}},
	}
	for i, in := range bad {
		if _, _, _, err := cleanTheme(in); !errors.Is(err, ErrInvalidTheme) {
			t.Errorf("case %d: want ErrInvalidTheme, got %v", i, err)
		}
	}

	in := ok
	in.CSS = `body{background:url(https://evil.example/x.png)}`
	if _, _, _, err := cleanTheme(in); !errors.Is(err, themecss.ErrForbidden) {
		t.Errorf("remote url: want ErrForbidden, got %v", err)
	}
}

func TestSameLook(t *testing.T) {
	a := &Theme{Name: "n", Appearance: "dark", Colors: map[string]string{"a": "#000000"}, CSS: "x"}
	b := &Theme{Name: "n", Appearance: "dark", Colors: map[string]string{"a": "#000000"}, CSS: "x"}
	if !sameLook(a, b) {
		t.Fatal("identical themes differ")
	}
	b.Colors = map[string]string{"a": "#000001"}
	if sameLook(a, b) {
		t.Fatal("colour change not seen")
	}
}
