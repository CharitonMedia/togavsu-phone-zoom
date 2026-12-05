package zoom

import (
	"strings"
	"testing"
)

func TestAdminScopes(t *testing.T) {
	if len(AdminScopes) != eight {
		t.Fatalf("len(AdminScopes) = %d, want 8", len(AdminScopes))
	}
	seen := map[string]bool{}
	for _, s := range AdminScopes {
		if !strings.HasSuffix(s, ":admin") {
			t.Errorf("scope %q missing :admin suffix", s)
		}
		if seen[s] {
			t.Errorf("duplicate scope %q", s)
		}
		seen[s] = true
	}
	required := []string{
		"phone:read:recording_transcript:admin",
		"phone:read:call_recording:admin",
		"phone:read:voicemail:admin",
		"user:read:list_users:admin",
		"phone:read:list_call_logs:admin",
		"meeting:read:summary:admin",
		"meeting:write:meeting:admin",
		"cloud_recording:read:meeting_transcript:admin",
	}
	for i, s := range required {
		if AdminScopes[i] != s {
			t.Errorf("AdminScopes[%d] = %q, want %q", i, AdminScopes[i], s)
		}
	}
}
