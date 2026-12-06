package archtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRepoFollowsRules is the enforcement: it fails when any non-test Go file
// breaks a rule. `go test ./...` (locally and in CI) runs it.
func TestRepoFollowsRules(t *testing.T) {
	root := filepath.Join("..", "..")
	var violations []Violation
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", "vendor", "testdata", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if rel == "internal/archtest/rules.go" {
			return nil // the rule source names the patterns it forbids
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		vs, err := CheckSource(rel, src, time.Now())
		if err != nil {
			return err
		}
		violations = append(violations, vs...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

// pastMistakes are verbatim snippets from this repo's history. Each rule must
// reject the code that was actually shipped, or the rule is not protecting anything.
var pastMistakes = []struct {
	name, rule, evidence, src string
}{
	{
		name: "gemini retry classified by error text", rule: RuleErrString, evidence: "#12, removed in this change (gemini.go before 34674d0..ba42b56)",
		src: `package p
func isRetryableGeminiError(err error) bool {
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "429") || strings.Contains(lower, "503") ||
		strings.Contains(lower, "resource_exhausted")
}`,
	},
	{
		name: "session already exists matched by text", rule: RuleErrString, evidence: "#17 (internal/agent/agent.go, 0a2af4c)",
		src: `package p
func isSessionAlreadyExistsError(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}`,
	},
	{
		name: "raw LINE user ID in a log line", rule: RuleUserIDLog, evidence: "internal/storage/storage.go before 34674d0",
		src: `package p
func f() {
	log.Printf("storage.AddNamecard: Firestore set failed (userID=%s cardID=%s): %v", userID, cardID, err)
}`,
	},
	{
		name: "raw user ID from a session in a log line", rule: RuleUserIDLog, evidence: "internal/memory/memory.go before 34674d0",
		src: `package p
func f() {
	log.Printf("persistSession: marshal failed (userID=%s sessionID=%s): %v", sess.UserID(), sess.ID(), err)
}`,
	},
	{
		name: "raw session ID (embeds user ID) in a log line", rule: RuleUserIDLog, evidence: "internal/memory/memory.go:528-707 and agent.go:305 on pstack/integrate; local_test server log showed the user ID",
		src: `package p
func f() {
	log.Printf("memory.FirestoreSessionService.persistSession: SaveDoc failed (userID=%s sessionID=%s): %v", redact.UserID(sess.UserID()), sess.ID(), err)
	log.Printf("agent.resolveSessionID: delete rotated session failed (userID=%s sessionID=%s): %v", redact.UserID(userID), oldSessionID, err)
}`,
	},
	{
		name: "test hook field on a production struct", rule: RuleTestSeam, evidence: "#4/#5 (cb19f6b singleHook)",
		src: `package p
type v struct {
	singleHook  func(ctx context.Context)
}`,
	},
	{
		name: "test-only method in production code", rule: RuleTestSeam, evidence: "internal/memory/memory.go ClearAll before ba42b56",
		src: `package p
// ClearAll clears all states in memory (used in testing).
func (s *UserStateStore) ClearAll() {}`,
	},
	{
		name: "interactive state without ExpiresAt", rule: RuleStateExpiry, evidence: "#10 (internal/bot/handlers.go before fd7c22d)",
		src: `package p
func f() {
		h.StateStore.Set(ctx, userID, models.UserState{
			Action: models.ActionAddingMemo,
			CardID: cardID,
		})
}`,
	},
	{
		name: "LINE SDK built with the default http.Client", rule: RuleExternalCall, evidence: "#12 (internal/bot/handlers.go before dcd862c)",
		src: `package p
func f() {
	msgAPI, err := messaging_api.NewMessagingApiAPI(channelAccessToken)
}`,
	},
	{
		name: "http.Client without Timeout", rule: RuleExternalCall, evidence: "#12 class",
		src: `package p
var c = &http.Client{}`,
	},
	{
		name: "internal code minting its own root context", rule: RuleExternalCall, evidence: "#12 (async worker used context.Background, cmd/server before dcd862c)",
		src: `package internal_p
func f() { ctx := context.Background(); _ = ctx }`,
	},
	{
		name: "storage failure result dropped", rule: RuleIgnoredStorage, evidence: "#13 (internal/bot/handlers.go:531 before e4c30d8)",
		src: `package p
func f() {
		h.Repo.RemoveRedundantData(ctx, userID)
}`,
	},
}

func TestRulesFailOnPastMistakes(t *testing.T) {
	for _, tc := range pastMistakes {
		t.Run(tc.name, func(t *testing.T) {
			path := "internal/x/x.go"
			vs, err := CheckSource(path, []byte(tc.src), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range vs {
				if v.Rule == tc.rule {
					return
				}
			}
			t.Fatalf("rule %q did not flag past mistake (%s):\n%s", tc.rule, tc.evidence, tc.src)
		})
	}
}

func TestRulesAcceptFixedCode(t *testing.T) {
	ok := `package p
func f() {
	log.Printf("failed (userID=%s session=%s): %v", redact.UserID(userID), redact.SessionID(sessionID), err)
	st := models.UserState{Action: a, ExpiresAt: now + config.InteractiveStateTimeoutSeconds}
	c := &http.Client{Timeout: time.Second}
	api, _ := messaging_api.NewMessagingApiAPI(tok, messaging_api.WithHTTPClient(c))
	if !h.Repo.UpdateNamecard(ctx, u, id, card) { return }
	var apiErr genai.APIError
	if errors.As(err, &apiErr) { return }
}`
	vs, err := CheckSource("internal/x/x.go", []byte(ok), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 0 {
		t.Fatalf("unexpected violations: %v", vs)
	}
}

func TestExceptions(t *testing.T) {
	const body = `package p
func f(err error) bool {
	%s
	return strings.Contains(err.Error(), "x")
}`
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name, comment string
		wantRule      bool
		wantAny       bool
	}{
		{"valid", `//archtest:allow errstring reason="ADK exposes no typed error" expires=2027-06-30 approved-by=kkdai`, false, false},
		{"expired", `//archtest:allow errstring reason="x" expires=2026-12-01 approved-by=kkdai`, false, true},
		{"no approver", `//archtest:allow errstring reason="x" expires=2027-06-30`, false, true},
		{"no expiry", `//archtest:allow errstring reason="x" approved-by=kkdai`, false, true},
		{"other rule", `//archtest:allow userid-log reason="x" expires=2027-06-30 approved-by=kkdai`, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := strings.Replace(body, "%s", tc.comment, 1)
			vs, err := CheckSource("internal/x/x.go", []byte(src), now)
			if err != nil {
				t.Fatal(err)
			}
			if (len(vs) > 0) != tc.wantAny {
				t.Fatalf("violations=%v wantAny=%v", vs, tc.wantAny)
			}
		})
	}
}
