package config

import (
	"slices"
	"testing"
)

func TestPasskeyOrigin(t *testing.T) {
	for _, tc := range []struct{ web, rp, origin string }{
		{"https://chat.example.org", "chat.example.org", "https://chat.example.org"},
		{"https://CHAT.example.org:443/web/", "chat.example.org", "https://chat.example.org"},
		{"https://chat.example.org:8443/app?x=y#login", "chat.example.org", "https://chat.example.org:8443"},
		{"http://localhost:80/dev", "localhost", "http://localhost"},
		{"http://localhost:5173", "localhost", "http://localhost:5173"},
		{"https://[::1]:8443/app", "", ""},
		{"https://127.0.0.1", "", ""},
		{"https://chat.example.org:00443/path", "chat.example.org", "https://chat.example.org"},
		{"https://chat.example.org:80", "chat.example.org", "https://chat.example.org:80"},
		{"https://bücher.example/", "xn--bcher-kva.example", "https://xn--bcher-kva.example"},
		{"", "", ""},
		{"//chat.example.org", "", ""},
		{"https://user@chat.example.org", "", ""},
		{"https://chat.example.org:70000", "", ""},
		{"ftp://chat.example.org", "", ""},
	} {
		t.Run(tc.web, func(t *testing.T) {
			tf := loadTwoFactorConfig("", tc.web)
			var want []string
			if tc.origin != "" {
				want = []string{tc.origin}
			}
			if tf.WebAuthnEnabled != (tc.rp != "") || tf.WebAuthnRPID != tc.rp || !slices.Equal(tf.WebAuthnOrigins, want) {
				t.Errorf("enabled=%v, rp=%q, origins=%v", tf.WebAuthnEnabled, tf.WebAuthnRPID, tf.WebAuthnOrigins)
			}
		})
	}
}
