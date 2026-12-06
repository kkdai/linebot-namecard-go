---
name: verify
description: Drive the real linebot-namecard-go server as a LINE user would — signed webhook in, bot's actual replies out — using local fakes for LINE, Gemini and Firestore. Use to prove any change to internal/bot, internal/agent, internal/flex, internal/storage or cmd/server behaves correctly, before claiming it works.
---

# Verify: namecard LINE bot

Surface: an HTTP webhook (`POST /`, `X-Line-Signature` = base64 HMAC-SHA256 of the body). A "user" is a signed LINE event; the "screen" is what the bot posts to LINE's reply API. Production's LINE API is unobservable locally, so this skill points the **real, unmodified server binary** at a fake that records every outbound request.

| External system | Replacement | What it means |
|---|---|---|
| LINE reply / loading / blob API | `fakes/main.go`, via `LINE_API_ENDPOINT`, `LINE_API_DATA_ENDPOINT` | replies are captured verbatim (text, quick replies, flex JSON) |
| Gemini (Vertex AI) | same fake, via `GOOGLE_VERTEX_BASE_URL`; fake OAuth `/token` | OCR returns a canned card; the ADK agent follows a fixed script |
| Firestore / RTDB / GCS | none: `NAMECARD_MEMORY_ONLY=1` skips every cloud client | data lives in process memory, empty at every launch |

Nothing here reads real credentials: `env -i` starts the server with fake values, a throwaway service account whose `token_uri` is the fake, and no ADC. Do not run `cmd/migrate-rtdb --apply`, and do not unset `NAMECARD_MEMORY_ONLY`.

## Launch

```bash
.claude/skills/verify/scripts/verify.sh launch
```

Builds the fakes and the server (`-race`; `RACE=0` to skip), starts both on 127.0.0.1, and returns once `GET /` answers 200 (`PORT` default 18090). Starts from empty memory, so no seed or migration is needed. It refuses to run if an instance from this worktree is still alive or the port is taken; one instance per worktree, never double-drive. It prints the evidence directory for this run.

CI runs the minimal journey (launch → image → query → postback → doctor → cleanup, asserting the replies) as `scripts/smoke.sh`.

## Doctor

```bash
.claude/skills/verify/scripts/verify.sh doctor
```

Read-only. Checks server and fake pids, that the port is owned by our server, `GET /` is 200, the server log confirms memory-only storage, **no `unknown` outbound request** was captured (the bot reached something the fake does not model), and no panic/data race. Run it first whenever anything looks off and again at the end of a proof. Non-zero exit = do not trust the instance.

## Drive

All commands take a `<label>` that names the evidence file. They print what the bot replied.

```bash
V=.claude/skills/verify/scripts/verify.sh
$V text <label> "<message>"          # user sends text
$V postback <label> "<data>"         # user taps a button / quick reply, e.g. "action=show_help"
$V image <label> [a|b]               # user uploads a photo; fake OCR returns card a (王大明) or b (李小華)
$V card-id <name>                    # newest card_id shown in a flex reply whose altText contains <name>
```

`VERIFY_USER` switches the LINE user id (state is per user). Handles come from the code: postback `action=` names are `postbackRoutes`/`cardPostbackRoutes` in `internal/bot/postback.go`; text commands are in `internal/bot/text.go`. Per-feature recipes: `features/README.md`.

## Evidence

Each run writes `.claude/skills/verify/evidence/<timestamp>/` (git-ignored, **survives cleanup**):

- `steps/NN-<label>.json`: the webhook sent, HTTP status, and every outbound request the bot made while handling it (including full flex JSON).
- `captured.jsonl`: every request the bot sent to the fakes, in order (LINE replies, loading animations, blob fetches, Gemini calls, token fetches).
- `server.log`, `fakes.log`.

Proof standard: send the real webhook, then show the bot's reply text/quick replies from `steps/*.json` and follow-up state (e.g. the next command behaves differently). Check the side effect, not just the reply (the card shows up in `show_stats`, the duplicate is gone on a second `remove`). Never poke internal state; there is no test-only endpoint. Gemini replies are fake: they prove wiring (prompt → parse → save → reply), not OCR or LLM quality.

## Cleanup

```bash
.claude/skills/verify/scripts/verify.sh cleanup
```

Stops exactly the server and fake pids that launch recorded (never by process name) and removes `.run/`. The evidence directory is left in place; confirm with `ls .claude/skills/verify/evidence/`.

## Gotchas

- **Not verifiable here:** real Firestore behavior (queries, indexes, NotFound handling, cache TTL vs. real latency), RTDB→Firestore migration, QR-code upload to GCS (signed URLs need a bucket), real Gemini OCR/ADK quality, LINE's rendering of flex messages, push messages, and signature rotation. Use unit tests or a staging check for those.
- Text queries run through the real ADK runner against the **scripted** fake: search_namecards(query) → display_namecard(first hit) → fixed final text. A query with no match returns "找不到符合的名片。". The ADK session service is in-memory here.
- The same card cannot be uploaded twice (duplicate detection by email/phone/name+company). To get a duplicate for the `remove` flow, upload card `b`, then edit its email to card a's (see `features/remove-duplicates.md`).
- Ports are fixed (default 18090), so launch fails when taken; set `PORT`. The fake picks a random port.
- Requires `go`, `openssl`, `curl`, `python3`, `lsof`.
