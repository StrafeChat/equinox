package config

import "testing"

func TestCommunityInviteURL(t *testing.T) {
	for _, value := range []string{"", "https://chat.example/invite/community", "http://localhost:3000/invite/test"} {
		if err := validateCommunityInviteURL(value); err != nil {
			t.Errorf("valid invite rejected: %v", err)
		}
	}
	for _, value := range []string{"javascript:alert(1)", "/invite/community", "https://user:password@chat.example/invite/test", "https://"} {
		if err := validateCommunityInviteURL(value); err == nil {
			t.Errorf("invalid invite accepted: %q", value)
		}
	}
}
