package main

import (
	"strings"
	"testing"
)

func TestRun_MissingProjectID(t *testing.T) {
	t.Setenv("PROJECT_ID", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	err := run([]string{"-dir", "../../eval/cards"})
	if err == nil {
		t.Fatal("expected error when PROJECT_ID is missing")
	}
	if !strings.Contains(err.Error(), "PROJECT_ID") {
		t.Errorf("expected actionable error mentioning PROJECT_ID, got: %v", err)
	}
}

func TestRun_UnreadableCredentialsPath(t *testing.T) {
	t.Setenv("PROJECT_ID", "demo-project")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent/path/to/creds.json")

	err := run([]string{"-dir", "../../eval/cards"})
	if err == nil {
		t.Fatal("expected error when GOOGLE_APPLICATION_CREDENTIALS points to missing file")
	}
	if !strings.Contains(err.Error(), "GOOGLE_APPLICATION_CREDENTIALS") {
		t.Errorf("expected error mentioning GOOGLE_APPLICATION_CREDENTIALS, got: %v", err)
	}
}
