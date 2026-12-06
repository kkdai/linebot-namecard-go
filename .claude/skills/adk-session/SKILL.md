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

Model of **one user** whose RunQuery calls run concurrently (3 calls, `MaxEvents=2`, 2 appends per call, idle timeout 1 tick, time ≤2 ticks, ≤5 sessions minted). One TLA+ step = one atomic step in the code (a block under `s.sessionMu`, or one session-service call).

| Property | In plain words | Harm if broken |
|---|---|---|
| `NoAlreadyExists` | A concurrent RunQuery never fails with "session … already exists" | User gets an error reply (issue #17) |
| `NoDeleteInUse` | Rotation never deletes a session another RunQuery is still using | That RunQuery's `AppendEvent` returns ErrNotFound → error reply, answer lost |
| `NoOrphanSession` | When all RunQuery calls return, the only session left is the active one | Session docs leak in Firestore; user's history silently splits |
| `MutualExclusion` (SessionLocks) | Two goroutines never hold the lock of the same session key | Corrupted/duplicated session writes |
| `LockMapEmptyAtRest` (SessionLocks) | After all callers finish, `sessionLocks` is empty | Lock map grows without bound (issue #11) |

### Results as of the sync commit

`./tla/run.sh` asserts each row. `current` = model of the code after #21 (`resolveSessionID` returning a `release` func, `inflightSessions`, `pendingDeletes`, decision re-made under `sessionMu`). `previous` = the code before #21 (commit `0a2af4c`/`539eb82`). The other variants are mutants of `current` with one safety mechanism removed.

| Model | Variant | Invariant | Expected | Meaning |
|---|---|---|---|---|
| SessionLifecycle | current | NoAlreadyExists, NoDeleteInUse, NoOrphanSession | pass | #17 and #21 fixes hold (3 requests, ≤5 sessions, time may pass at any point) |
| SessionLifecycle | previous | NoAlreadyExists | pass | #17 fix held |
| SessionLifecycle | previous | NoDeleteInUse | fail | old finding 1 (see below) |
| SessionLifecycle | previous | NoOrphanSession | fail | old finding 2 (see below) |
| SessionLifecycle | no_ensure | NoAlreadyExists | fail | remove `ensureSessionExists` → reproduces #17 |
| SessionLifecycle | ensure_strict | NoAlreadyExists | fail | `ensureSessionExists` not tolerating "already exists" → #17 |
| SessionLifecycle | no_pin | NoDeleteInUse | fail | `current` without the `inflightSessions[old] > 0` check → delete in use |
| SessionLifecycle | stale_keep | NoOrphanSession | fail | `current` without the "adopt current" case and keeping the snapshot sid → orphan |
| SessionLocks | current | both | pass | refcount protocol is sound |
| SessionLocks | no_cleanup | LockMapEmptyAtRest | fail | never delete entry → #11 leak |
| SessionLocks | no_refcount | MutualExclusion | fail | delete entry on every unlock → two holders |

The `current` passes are not vacuous: TLC reaches states with a pending delete, a release-time delete, an "adopt current" decision and three rotations.

### Findings fixed by #21 (kept as the `previous` rows)

1. **NoDeleteInUse.** Request A resolves S1; another request pushes S1 to the event cap; request C's `resolveSessionID` rotates to S2 and `sessionService.Delete(S1)` while A is still in `runner.Run`; A's next `AppendEvent` fails with `session not found`. Fix: `inflightSessions` pin + `pendingDeletes`, delete on the last `release()`.
2. **NoOrphanSession.** Request B reads `state=S1`; before its second `sessionMu` block C rotates to S2 and deletes S1; B's old "keep" branch wrote the stale snapshot sid back over C's rotation, so S2 was never deleted. Fix: the decision is re-made under the lock from `activeSessions[userID]` (`case current.sessionID != state.sessionID` adopts it).

Real-code replays live in `internal/agent/session_rotation_test.go` (`TestReplay*`, `TestSessionRotation_*`).

## Covered code

Sync commit and versions (move these forward only after you have confirmed the models describe the code at the new commit):

**Sync commit:** `89625a3` — the models were confirmed against the **uncommitted #21 fix in worktree `fix/21`** (`resolveSessionID`/`releaseSession`/`deleteRotatedSession`); `sync-check.sh` will report "changed" until that fix is committed. After it is committed, re-run `./tla/run.sh`, diff the fix commit against the model once more, then move this to that commit.
**ADK version modelled:** `v1.9.0`

| Code | Model |
|---|---|
| `internal/agent/agent.go`: `resolveSessionID` (snapshot under `sessionMu`; event-count `Get` outside the lock; second `sessionMu` block with `switch` rotate/adopt/rotate/keep, `inflightSessions[resolved]++`, `pendingDeletes` or delete-now; `deleteRotatedSession` after unlock) | `Snapshot`, `EventCheck`, `Decide`, `DeleteOld` in `SessionLifecycle.tla` |
| `internal/agent/agent.go`: `releaseSession` (via `RunQuery`'s `defer release()`, also on error paths), `deleteRotatedSession` | `Finish`, `ReleaseDelete` |
| `internal/agent/agent.go`: `ensureSessionExists`, `isSessionAlreadyExistsError`, `RunQuery` | `EnsureGet`, `EnsureCreate`, `Finish` |
| ADK `runner.Run` with `AutoCreateSession: true` (`Get`, then `Create` on miss) | `RunGet`, `RunCreate`, `Append` |
| ADK `session` in-memory `Create` ("already exists"), `Delete`, `AppendEvent` (ErrNotFound) | semantics of those actions |
| `internal/memory/memory.go`: `lockSession`, `sessionLockEntry` | `SessionLocks.tla` |
| `internal/memory/memory.go`: `FirestoreSessionService.Create/Get/Delete/AppendEvent` | each is one atomic step (the per-session lock serialises them) |
| `internal/config/config.go`: `ADKSessionIdleTimeoutSeconds`, `ADKSessionMaxEvents`, `ADKSessionDeleteTimeoutSeconds` | `IdleTimeout`, `MaxEvents` (scaled down); delete timeout not modelled |

### Assumptions and what is NOT covered

- One Cloud Run instance. `activeSessions` is a process-local map, so two instances can disagree on the active session; Firestore hydration is treated as "the service has the session".
- One user. Sessions of different users are independent (keys include user id).
- Time may pass at any point for `current` (a run longer than the idle timeout is covered because the session is pinned); the `previous` rows only let time pass while no request was in flight.
- `deleteRotatedSession` failures (timeout, Firestore error) are only logged in the code and are not modelled: a failed delete leaves a stray session doc. `context.WithoutCancel` only stops a cancelled request context from causing that failure (checked by `TestSessionRotation_DeferredDeleteSucceedsWhenCtxCancelled`, not by TLA+).
- `AppendEvent` count per run, `MaxEvents`, and session count are scaled down; a pass is a pass for that bound (3 requests, ≤5 sessions), not a proof for all sizes.
- Firestore persistence errors, event trimming (`MaxPayloadBytes`), `FirestoreMemoryService`, and the `Create` path with empty SessionID are not modelled. `SessionLocks` models one key with 3 goroutines × 2 lock cycles.

## When the code changes

1. `./tla/sync-check.sh`. Silent "unchanged" → nothing to do except run `./tla/run.sh` if you touched anything near it.
2. If it lists changed files: read the diff against the table above. If a step was added/removed/reordered between locks or service calls, update the matching action in `tla/*.tla`; keep names from the code.
3. `./tla/run.sh`. Read a result that differs from the table like this:
   - A `current` row flipped to **fail** → either you introduced a real bug (show the counterexample path in code words, fix the code) or the model no longer matches (fix the model). Decide by replaying the path against the real code (see the replay test pattern); never weaken an invariant to get green.
   - A broken-variant row now **passes** → the model lost the ability to see that bug; fix the model before trusting anything else.
4. Only then move **Sync commit** (and **ADK version modelled** if `go.mod` changed) to the current `git rev-parse --short HEAD`.

Keep `previous` and the mutants: they are the proof that each property can fail. When the code changes shape again, change `current` to match, and re-derive each mutant by removing the same mechanism from the new code.

Do not modify product code to make the checks pass without the user asking; open an issue with the counterexample instead.
