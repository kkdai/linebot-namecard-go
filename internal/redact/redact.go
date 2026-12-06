// Package redact turns identifiers that must not appear in server logs into
// stable, non-reversible references.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// UserID returns a short stable reference for a LINE user ID so log lines
// about the same user can be correlated without exposing the ID itself.
// Every log call that mentions a user must pass the ID through this function;
// internal/archtest fails the build otherwise.
func UserID(userID string) string {
	if userID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(userID))
	return hex.EncodeToString(sum[:4])
}

// SessionID returns a loggable form of an ADK session ID. Session IDs are
// built as "<userID>:<suffix>", so the raw ID contains the LINE user ID; this
// keeps the suffix and replaces the user part with UserID's reference. The ID
// itself (and the Firestore documents named after it) is unchanged.
func SessionID(sessionID string) string {
	if i := strings.LastIndex(sessionID, ":"); i >= 0 {
		return UserID(sessionID[:i]) + sessionID[i:]
	}
	return UserID(sessionID)
}
