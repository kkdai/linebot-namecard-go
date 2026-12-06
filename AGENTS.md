# AGENTS.md

LINE namecard bot (Go, Gemini/ADK, Firestore) deployed to Cloud Run. Read by every
agent (Claude Code, agy). Keep it short; a rule only belongs here if a human
judgment is needed or the table below says what enforces it.

## Before you finish (same commands as CI)

```
gofmt -l .                      # must print nothing
go build ./... && go vet ./... && go test -race -count=1 ./...
CGO_ENABLED=0 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
MODE=go DOCKER_BUILD=0 ./scripts/local_test.sh
```

`go test ./...` includes `internal/archtest`, which enforces the structural rules
below. Its error message names the replacement to use.

## Safety

- Never read or print production credentials or env values. Tests use fakes only.
- Never connect to production Firestore, Gemini, LINE or Cloud Run from tests or scripts.
- Never run `cmd/migrate-rtdb --apply` or deploy unless the user asks in this session.
- No real `.run.app` URLs, GCP project ids/numbers or emails in files.

## Rule table: rule ↔ what enforces it

| Rule | Evidence | Enforced by |
|---|---|---|
| A failed Firestore write/delete is never reported as success; callers check the result of `AddNamecard`/`UpdateNamecard*`/`RemoveRedundantData` and reply 儲存失敗，請稍後再試 | #9, #13 (`RemoveRedundantData` result dropped), #1 | `archtest` rule `ignored-storage-result` (dropping the result fails); storage tests that make `SetCard` fail |
| Never branch on error text (`strings.Contains(err.Error(), …)`); use `errors.Is/As` | #12 (`"unavailable"`), #17 (`"already exists"`) | `archtest` rule `errstring`. The single approved exception is on `isSessionAlreadyExistsError` and expires |
| No test hooks/setters/test-only helpers in production code; inject a small interface and fake it in `_test.go` | #4 (`singleHook`), #5, leftover `UploadQRFunc`/`ClearAll` | `archtest` rule `test-seam` (names containing `Hook`/`ForTest`, docs saying “used in tests”) |
| Every interactive `models.UserState` has `ExpiresAt` | #10 | `archtest` rule `state-expiry`; `UserStateStore.Get` also treats `ExpiresAt <= 0` as expired |
| Every call that leaves the process has a timeout and derives from the caller's `ctx`: no `http.DefaultClient`, no `http.Client{}`/`http.Server{}` without timeouts, LINE SDK built with `WithHTTPClient`, no `context.Background()` under `internal/` | #12 | `archtest` rule `external-call` |
| Never log a raw LINE user ID or session ID (it embeds the user ID); log `redact.UserID(id)` / `redact.SessionID(id)` | PII in logs (`userID=%s` in 30+ log lines) | `archtest` rule `userid-log` |
| Code is gofmt-formatted and lint-clean | #14 (agy output not gofmt'd) | CI: `gofmt -l .` + golangci-lint + staticcheck (`.golangci.yml`) |
| Errors shown to LINE users are fixed friendly text; details only in server logs | #13 | Judgment call, review only |
| Do not change user-facing behavior in refactors/cleanups | — | Judgment call; handler tests pin replies |

## Exceptions to archtest rules

Put a comment on the offending line (or the line above):

```go
//archtest:allow <rule> reason="why" expires=YYYY-MM-DD approved-by=<human name>
```

`approved-by` must be a human who approved it. Agents do not approve their own
exceptions. A missing field or an expired date fails the test.

## When the operator corrects you

Fix the mistake, then add a row above. If the rule was already in the table and
nothing enforced it, that is a repeat: enforce it in the same change (architecture,
then types, then an archtest/lint rule, then a test; docs last). Add a fixture to
`pastMistakes` in `internal/archtest/archtest_test.go` that is the code that was
actually wrong. Delete a row when the mistake can no longer be written.
