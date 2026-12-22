package spaces

import (
	"strings"
	"testing"

	"github.com/StrafeChat/equinox/internal/config"
)

func TestInviteLinkPreviewTags(t *testing.T) {
	cfg := &config.Config{}
	cfg.Mail.InstanceName = "Strafe"
	cfg.App.WebURL = "https://chat.example/"
	p := &InvitePreview{
		Space:       &Space{Name: `"><script>alert(1)</script>`, Description: "Pixel\n\n art <3", Icon: "https://cdn.example/i.png"},
		InviterName: "Maya",
		MemberCount: 12345,
	}
	got := inviteLinkPreviewTags(cfg, p, "abc%40b.example")

	if strings.Contains(got, "<script") {
		t.Fatalf("space name is not escaped:\n%s", got)
	}
	if strings.Contains(got, "Maya") {
		t.Fatalf("the inviter must not be in the card:\n%s", got)
	}
	for _, want := range []string{
		`property="og:site_name" content="Strafe"`,
		`property="og:description" content="12,345 members. Pixel art &lt;3"`,
		`property="og:url" content="https://chat.example/invite/abc%40b.example"`,
		`property="og:image" content="https://cdn.example/i.png"`,
		`name="robots" content="noindex"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
}

func TestInviteLinkPreviewFallbacks(t *testing.T) {
	cfg := &config.Config{}
	cfg.App.WebURL = "https://chat.example"
	p := &InvitePreview{Space: &Space{Name: "Quiet", Icon: "javascript:alert(1)"}, MemberCount: 1}
	got := inviteLinkPreviewTags(cfg, p, "x")
	if !strings.Contains(got, "It has 1 member.") || !strings.Contains(got, "https://chat.example/icons/icon-512.png") {
		t.Fatalf("unexpected fallback tags:\n%s", got)
	}
	if strings.Contains(got, "javascript:") {
		t.Fatalf("image is not limited to http(s):\n%s", got)
	}

	p.Space.Description = strings.Repeat("é", 500)
	if d := []rune(inviteLinkPreviewDescription(p)); len(d) > linkPreviewDescriptionMax+20 || d[len(d)-1] != '…' {
		t.Fatalf("description is not shortened: %d runes", len(d))
	}
}
