---
name: adk-session
description: Formal (TLA+/TLC) check of the ADK conversation-session lifecycle — session rotation, concurrent RunQuery calls of one user, and the per-session lock map. Use when changing resolveSessionID, ensureSessionExists, RunQuery, FirestoreSessionService (lockSession/Create/Get/Delete/AppendEvent), the runner's AutoCreateSession, or the ADK version.
---

# adk-session: formal check of session rotation and concurrent creation

Run it (about 10 s, needs Java; installs nothing into the repo):

```sh
./tla/run.sh            # all models; ./tla/run.sh SessionLocks for one
./tla/sync-check.sh     # did the covered code change since the models were confirmed?
```

`run.sh` downloads `tla2tools.jar` v1.7.4 (SHA-256 pinned) into `tla/.tools/` (git-ignored). No Java: `brew install openjdk` (the script also finds `/opt/homebrew/opt/openjdk/bin/java`, or set `JAVA=`).
Exit 0 and `ALL MODEL CHECKS AS EXPECTED` means every row of the table below came out as listed.

Read any counterexample with the pstack `/statechart` skill: point it at a copy of `tla/SessionLifecycle.tla` and the config with only the broken invariant (`VERBOSE=1 ./tla/run.sh` prints raw TLC output). It shows each violation as its shortest path in words.

## What is verified

Model of **one user** whose RunQuery calls run concurrently (3 calls, `MaxEvents=2`, 2 appends per call, idle timeout 1 tick, ≤5 sessions minted). One TLA+ step = one atomic step in the code (a block under `s.sessionMu`, or one session-service call).

| Property | In plain words | Harm if broken |
|---|---|---|
| `NoAlreadyExists` | A concurrent RunQuery never fails with "session … already exists" | User gets an error reply (issue #17) |
| `NoDeleteInUse` | Rotation never deletes a session another RunQuery is still using | That RunQuery's `AppendEvent` returns ErrNotFound → error reply, answer lost |
| `NoOrphanSession` | When all RunQuery calls return, the only session left is the active one | Session docs leak in Firestore; user's history silently splits |
| `MutualExclusion` (SessionLocks) | Two goroutines never hold the lock of the same session key | Corrupted/duplicated session writes |
| `LockMapEmptyAtRest` (SessionLocks) | After all callers finish, `sessionLocks` is empty | Lock map grows without bound (issue #11) |

### Results as of the sync commit

`./tla/run.sh` asserts each row. `current` = model of today's code; other variants are broken (or candidate-fixed) versions.

| Model | Variant | Invariant | Expected | Meaning |
|---|---|---|---|---|
| SessionLifecycle | current | NoAlreadyExists | pass | #17 fix holds |
| SessionLifecycle | current | NoDeleteInUse | **fail** | **bug in current code (finding 1)** |
| SessionLifecycle | current | NoOrphanSession | **fail** | **bug in current code (finding 2)** |
| SessionLifecycle | no_ensure | NoAlreadyExists | fail | remove `ensureSessionExists` → reproduces #17 |
| SessionLifecycle | ensure_strict | NoAlreadyExists | fail | `ensureSessionExists` not tolerating "already exists" → #17 |
| SessionLifecycle | candidate | all three | pass | sketch of one fix (pin session while in use, re-decide under lock, deferred delete) — proves the properties are satisfiable; it is NOT product code |
| SessionLocks | current | both | pass | refcount protocol is sound |
| SessionLocks | no_cleanup | LockMapEmptyAtRest | fail | never delete entry → #11 leak |
| SessionLocks | no_refcount | MutualExclusion | fail | delete entry on every unlock → two holders |

### Findings (current code violates these — product code intentionally untouched)

1. **NoDeleteInUse.** Three quick messages from one user near the 40-event cap: request A resolves session S1; another request pushes S1 to the cap; request C's `resolveSessionID` sees `Events().Len() >= maxEvents`, rotates to S2 and `sessionService.Delete(S1)` while A is still in `runner.Run`; A's next `AppendEvent` fails with `session not found` and A's `RunQuery` returns an error.
2. **NoOrphanSession.** Request B reads `state=S1` (not at cap yet) and, before its second `sessionMu` block, request C rotates to S2 and deletes S1. B's "keep" branch then does `s.activeSessions[userID] = {state.sessionID (stale S1), now}`, overwriting C's rotation. `ensureSessionExists` recreates S1; S2 (used by C) is no longer active and is never deleted.

Both reproduce on the real code with `replay_findings_test.go.txt` in this folder (copy to `internal/agent/zz_replay_test.go`, `go test ./internal/agent -run TestReplay -v`, delete it again; it asserts the buggy behaviour, so it must not stay in the tree — once a finding is fixed its replay fails with "finding not reproduced", which is the cue to flip the `current` row in `run.sh` to `pass`).

## Covered code

Sync commit and versions (move these forward only after you have confirmed the models describe the code at the new commit):

**Sync commit:** `539eb82` (code in the files below is unchanged since; last diff since 0a2af4c was log redaction of user and session IDs, an archtest:allow comment on isSessionAlreadyExistsError, and unmodelled config fields — none change a modelled step)
**ADK version modelled:** `v1.9.0`

| Code | Model |
|---|---|
| `internal/agent/agent.go`: `resolveSessionID` (two `sessionMu` blocks, event-count `Get` outside the lock, adopt/rotate/keep branches, `Delete` of `oldSessionID`) | `Snapshot`, `EventCheck`, `Decide`, `DeleteOld` in `SessionLifecycle.tla` |
| `internal/agent/agent.go`: `ensureSessionExists`, `isSessionAlreadyExistsError`, `RunQuery` | `EnsureGet`, `EnsureCreate`, `Finish` |
| ADK `runner.Run` with `AutoCreateSession: true` (`Get`, then `Create` on miss) | `RunGet`, `RunCreate`, `Append` |
| ADK `session` in-memory `Create` ("already exists"), `Delete`, `AppendEvent` (ErrNotFound) | semantics of those actions |
| `internal/memory/memory.go`: `lockSession`, `sessionLockEntry` | `SessionLocks.tla` |
| `internal/memory/memory.go`: `FirestoreSessionService.Create/Get/Delete/AppendEvent` | each is one atomic step (the per-session lock serialises them) |
| `internal/config/config.go`: `ADKSessionIdleTimeoutSeconds`, `ADKSessionMaxEvents` | `IdleTimeout`, `MaxEvents` (scaled down) |

### Assumptions and what is NOT covered

- One Cloud Run instance. `activeSessions` is a process-local map, so two instances can disagree on the active session; Firestore hydration is treated as "the service has the session".
- One user. Sessions of different users are independent (keys include user id).
- A RunQuery finishes within the idle timeout, so time ticks only when no request is mid-flight (idle rotation vs in-flight work is excluded).
- `AppendEvent` count per run, `MaxEvents`, and session count are scaled down; a pass is a pass for that bound (3 requests, ≤5 sessions), not a proof for all sizes.
- Firestore persistence errors, event trimming (`MaxPayloadBytes`), `FirestoreMemoryService`, and the `Create` path with empty SessionID are not modelled. `SessionLocks` models one key with 3 goroutines × 2 lock cycles.

## When the code changes

1. `./tla/sync-check.sh`. Silent "unchanged" → nothing to do except run `./tla/run.sh` if you touched anything near it.
2. If it lists changed files: read the diff against the table above. If a step was added/removed/reordered between locks or service calls, update the matching action in `tla/*.tla`; keep names from the code.
3. `./tla/run.sh`. Read a result that differs from the table like this:
   - A `current` row flipped from fail to pass after you fixed a finding → intended; set that row to `pass` in `run.sh` and this table, and delete/flip the finding.
   - A `current` row flipped to **fail** → either you introduced a real bug (show the counterexample path in code words, fix the code) or the model no longer matches (fix the model). Decide by replaying the path against the real code (see the replay test pattern); never weaken an invariant to get green.
   - A broken-variant row now **passes** → the model lost the ability to see that bug; fix the model before trusting anything else.
4. Only then move **Sync commit** (and **ADK version modelled** if `go.mod` changed) to the current `git rev-parse --short HEAD`.

Do not modify product code to make the checks pass without the user asking; open an issue with the counterexample instead.
