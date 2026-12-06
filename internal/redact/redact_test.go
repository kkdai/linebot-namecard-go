package redact

import (
	"strings"
	"testing"
)

func TestUserID(t *testing.T) {
	const id = "U1234567890abcdef1234567890abcdef"
	got := UserID(id)
	if got == "" || strings.Contains(got, id) || strings.Contains(id, got) {
		t.Fatalf("UserID(%q) = %q, must not expose the original ID", id, got)
	}
	if got != UserID(id) {
		t.Errorf("UserID must be stable for the same input")
	}
	if got == UserID(id+"x") {
		t.Errorf("different users should map to different references")
	}
	if UserID("") != "" {
		t.Errorf("empty ID should stay empty")
	}
}

func TestSessionID(t *testing.T) {
	const user = "U1234567890abcdef1234567890abcdef"
	got := SessionID(user + ":1765000000-3")
	if strings.Contains(got, user) {
		t.Fatalf("SessionID leaked the user ID: %q", got)
	}
	if want := UserID(user) + ":1765000000-3"; got != want {
		t.Errorf("SessionID = %q, want %q", got, want)
	}
	if strings.Contains(SessionID(user), user) {
		t.Errorf("session ID without a suffix must still be hashed")
	}
}
