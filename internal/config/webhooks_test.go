package config

import (
	"slices"
	"testing"
)

// The official account posts under the instance's name (instance/notices.go: the mail
// InstanceName); no webhook or bridged person may take that name (spec 5.4 rule 2), on top of
// RESERVED_NAMES.
func TestWebhookReservedNamesIncludeOfficialDisplayName(t *testing.T) {
	t.Setenv("RESERVED_NAMES", "Acme Support")
	w := loadWebhooksConfig("chat.example.com")
	for _, want := range []string{"Acme Support", "chat.example.com"} {
		if !slices.Contains(w.ReservedNames, want) {
			t.Errorf("reserved names %v lack %q", w.ReservedNames, want)
		}
	}
	if w := loadWebhooksConfig(""); slices.Contains(w.ReservedNames, "") {
		t.Errorf("an empty instance name must not be reserved: %v", w.ReservedNames)
	}
}
