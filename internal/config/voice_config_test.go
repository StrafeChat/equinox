package config

import "testing"

// The compose deployment always sets LIVEKIT_URL; an operator without voice leaves the key
// pair empty. That must start with voice off, not refuse to start.
func TestVoiceIsOnlyEnabledByItsKeys(t *testing.T) {
	for _, tc := range []struct {
		name            string
		url, key, sec   string
		enabled, failed bool
	}{
		{"nothing set", "", "", "", false, false},
		{"url without keys (compose without voice)", "wss://chat.example/livekit", "", "", false, false},
		{"everything set", "wss://chat.example/livekit", "key", "secretsecretsecretsecretsecretsecret", true, false},
		{"half a key pair", "wss://chat.example/livekit", "key", "", true, true},
		{"keys without url", "", "key", "secretsecretsecretsecretsecretsecret", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LIVEKIT_URL", tc.url)
			t.Setenv("LIVEKIT_INTERNAL_URL", "")
			t.Setenv("LIVEKIT_API_KEY", tc.key)
			t.Setenv("LIVEKIT_API_SECRET", tc.sec)
			v := loadVoiceConfig()
			if v.Enabled != tc.enabled {
				t.Fatalf("enabled = %v, want %v", v.Enabled, tc.enabled)
			}
			if err := validateVoice(v); (err != nil) != tc.failed {
				t.Fatalf("validateVoice = %v, want failure %v", err, tc.failed)
			}
		})
	}
}
