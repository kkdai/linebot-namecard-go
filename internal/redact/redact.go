// Package redact turns identifiers that must not appear in server logs into
// stable, non-reversible references.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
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
