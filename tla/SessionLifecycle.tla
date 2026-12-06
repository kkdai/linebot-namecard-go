---------------------------- MODULE SessionLifecycle ----------------------------
(***************************************************************************)
(* Model of ONE user's concurrent ADKService.RunQuery calls.               *)
(*                                                                         *)
(* Code covered (see .claude/skills/adk-session/SKILL.md):                 *)
(*   internal/agent/agent.go   resolveSessionID, ensureSessionExists,      *)
(*                             RunQuery                                    *)
(*   ADK runner.Run            AutoCreateSession (Get, then Create)        *)
(*   internal/memory/memory.go FirestoreSessionService Create/Get/         *)
(*                             AppendEvent/Delete (each op is atomic: the  *)
(*                             per-session lock serialises them; the lock  *)
(*                             itself is checked in SessionLocks.tla)      *)
(*                                                                         *)
(* One TLA+ action = one atomic step in the code: either a block under     *)
(* s.sessionMu, or ONE call into the session service.  Everything between *)
(* two such steps is where another RunQuery can interleave.                *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Reqs,          \* concurrent RunQuery calls of one user, e.g. {r1, r2, r3}
    MaxEvents,     \* config.ADKSessionMaxEvents (production 40, scaled down)
    Appends,       \* events one run appends via AppendEvent (user msg + reply)
    IdleTimeout,   \* config.ADKSessionIdleTimeoutSeconds (scaled down)
    MaxTime,       \* clock bound
    MaxSeq,        \* bound on s.sessionSeq (number of sessions ever minted)
    Variant        \* "current" = code after #21 (fix/21)
                   \* "previous" = code at 0a2af4c (before #21)
                   \* mutants of current: "no_ensure" | "ensure_strict" |
                   \*                     "no_pin" | "stale_keep"

NoSid == 0
SessIds == 1..MaxSeq

\* Everything except "previous" has the #21 structure: inflightSessions pins,
\* pendingDeletes, decision re-made under sessionMu, release in RunQuery's defer.
Modern == Variant # "previous"
Pinned == Modern /\ Variant # "no_pin"

VARIABLES
    active,    \* s.activeSessions[userID]: [sid, last]; sid = NoSid when absent
    seq,       \* s.sessionSeq
    now,       \* s.now()
    sessions,  \* set of session ids that exist in the session service
    events,    \* events[sid] = number of events in that session
    inflight,  \* s.inflightSessions (current): requests using each sid
    pendDel,   \* s.pendingDeletes (current): rotated sids waiting for inflight=0
    pc,        \* per request program counter
    snapSid,   \* `state` read under sessionMu at the top of resolveSessionID
    needRot,   \* `needRotate`
    oldSid,    \* `oldSessionID`
    sid,       \* `resolvedID`
    done,      \* events this request has appended so far
    failure    \* "none" | "already_exists" | "not_found"

vars == <<active, seq, now, sessions, events, inflight, pendDel,
          pc, snapSid, needRot, oldSid, sid, done, failure>>

Idle(last) == now - last >= IdleTimeout

Init ==
    /\ active = [sid |-> NoSid, last |-> 0]
    /\ seq = 0
    /\ now = 0
    /\ sessions = {}
    /\ events = [i \in SessIds |-> 0]
    /\ inflight = [i \in SessIds |-> 0]
    /\ pendDel = {}
    /\ pc = [r \in Reqs |-> "start"]
    /\ snapSid = [r \in Reqs |-> NoSid]
    /\ needRot = [r \in Reqs |-> FALSE]
    /\ oldSid = [r \in Reqs |-> NoSid]
    /\ sid = [r \in Reqs |-> NoSid]
    /\ done = [r \in Reqs |-> 0]
    /\ failure = [r \in Reqs |-> "none"]

Fail(r, why) ==
    /\ failure' = [failure EXCEPT ![r] = why]
    /\ pc' = [pc EXCEPT ![r] = IF Modern THEN "finish" ELSE "failed"]

\* Remove a session from the service (FirestoreSessionService.Delete).
DropSession(s) ==
    /\ sessions' = sessions \ {s}
    /\ events' = [events EXCEPT ![s] = 0]

(* ---- resolveSessionID ------------------------------------------------- *)

\* s.sessionMu.Lock(); state, exists := s.activeSessions[userID]; ...
\* needRotate := !exists || state.sessionID == "" || idle
Snapshot(r) ==
    /\ pc[r] = "start"
    /\ snapSid' = [snapSid EXCEPT ![r] = active.sid]
    /\ needRot' = [needRot EXCEPT ![r] = active.sid = NoSid \/ Idle(active.last)]
    /\ pc' = [pc EXCEPT ![r] = IF active.sid = NoSid \/ Idle(active.last)
                               THEN "decide" ELSE "evcheck"]
    /\ UNCHANGED <<active, seq, now, sessions, events, inflight, pendDel,
                   oldSid, sid, done, failure>>

\* if !needRotate { sessionService.Get(state.sessionID) ... Len() >= maxEvents }
\* (outside sessionMu)
EventCheck(r) ==
    /\ pc[r] = "evcheck"
    /\ needRot' = [needRot EXCEPT ![r] =
                     snapSid[r] \in sessions /\ events[snapSid[r]] >= MaxEvents]
    /\ pc' = [pc EXCEPT ![r] = "decide"]
    /\ UNCHANGED <<active, seq, now, sessions, events, inflight, pendDel,
                   snapSid, oldSid, sid, done, failure>>

\* Second s.sessionMu block.
\* "previous": adopt / rotate / keep decided from the stale snapshot.
\* Modern (#21): switch { current empty or idle -> rotate;
\*                        current != snapshot -> adopt current;
\*                        needRotate -> rotate; default -> keep current },
\* then inflightSessions[resolved]++ and, for a rotated-out session, either
\* pendingDeletes (still pinned) or delete-now.
CurSid == active.sid

Decide(r) ==
    /\ pc[r] = "decide"
    /\ IF Variant = "previous"
       THEN IF needRot[r]
            THEN IF active.sid # NoSid /\ active.sid # snapSid[r]
                       /\ ~Idle(active.last)
                 THEN \* another request already rotated: adopt its session
                      /\ active' = [sid |-> active.sid, last |-> now]
                      /\ sid' = [sid EXCEPT ![r] = active.sid]
                      /\ oldSid' = [oldSid EXCEPT ![r] = NoSid]
                      /\ UNCHANGED <<seq, inflight, pendDel>>
                 ELSE /\ seq < MaxSeq
                      /\ seq' = seq + 1
                      /\ active' = [sid |-> seq + 1, last |-> now]
                      /\ sid' = [sid EXCEPT ![r] = seq + 1]
                      /\ oldSid' = [oldSid EXCEPT ![r] = active.sid]
                      /\ UNCHANGED <<inflight, pendDel>>
            ELSE \* keep: NOTE it writes back the stale snapshot sid
                 /\ active' = [sid |-> snapSid[r], last |-> now]
                 /\ sid' = [sid EXCEPT ![r] = snapSid[r]]
                 /\ oldSid' = [oldSid EXCEPT ![r] = NoSid]
                 /\ UNCHANGED <<seq, inflight, pendDel>>
       ELSE LET caseA == active.sid = NoSid \/ Idle(active.last)
                caseB == ~caseA /\ active.sid # snapSid[r] /\ Variant # "stale_keep"
                caseC == ~caseA /\ ~caseB /\ needRot[r]
                rotate == caseA \/ caseC
                keepSid == IF Variant = "stale_keep" THEN snapSid[r] ELSE active.sid
                res == IF rotate THEN seq + 1 ELSE IF caseB THEN active.sid ELSE keepSid
                old == IF rotate THEN active.sid ELSE NoSid
            IN  /\ (rotate => seq < MaxSeq)
                /\ seq' = IF rotate THEN seq + 1 ELSE seq
                /\ active' = [sid |-> res, last |-> now]
                /\ sid' = [sid EXCEPT ![r] = res]
                /\ inflight' = IF Pinned THEN [inflight EXCEPT ![res] = @ + 1] ELSE inflight
                /\ IF old # NoSid /\ Pinned /\ inflight[old] > 0
                   THEN /\ pendDel' = pendDel \cup {old}
                        /\ oldSid' = [oldSid EXCEPT ![r] = NoSid]
                   ELSE /\ pendDel' = pendDel \ {old}
                        /\ oldSid' = [oldSid EXCEPT ![r] = old]
    /\ pc' = [pc EXCEPT ![r] = "delete"]
    /\ UNCHANGED <<now, sessions, events, snapSid, needRot, done, failure>>

\* sessionService.Delete(oldSessionID) after releasing sessionMu
\* (deleteRotatedSession: context.WithoutCancel + timeout, errors only logged).
DeleteOld(r) ==
    /\ pc[r] = "delete"
    /\ pc' = [pc EXCEPT ![r] = IF Variant = "no_ensure" THEN "run_get" ELSE "ens_get"]
    /\ IF oldSid[r] = NoSid
       THEN UNCHANGED <<sessions, events>>
       ELSE DropSession(oldSid[r])
    /\ UNCHANGED <<active, seq, now, inflight, pendDel, snapSid, needRot, oldSid, sid,
                   done, failure>>

(* ---- ensureSessionExists ---------------------------------------------- *)

\* sessionService.Get(...) succeeded -> return nil
EnsureGet(r) ==
    /\ pc[r] = "ens_get"
    /\ pc' = [pc EXCEPT ![r] = IF sid[r] \in sessions THEN "run_get" ELSE "ens_create"]
    /\ UNCHANGED <<active, seq, now, sessions, events, inflight, pendDel,
                   snapSid, needRot, oldSid, sid, done, failure>>

\* sessionService.Create(...); "already exists" is tolerated (commit 0a2af4c)
EnsureCreate(r) ==
    /\ pc[r] = "ens_create"
    /\ IF sid[r] \in sessions
       THEN IF Variant = "ensure_strict"
            THEN /\ Fail(r, "already_exists")
                 /\ UNCHANGED <<sessions, events>>
            ELSE /\ pc' = [pc EXCEPT ![r] = "run_get"]
                 /\ UNCHANGED <<sessions, events, failure>>
       ELSE /\ sessions' = sessions \cup {sid[r]}
            /\ events' = [events EXCEPT ![sid[r]] = 0]
            /\ pc' = [pc EXCEPT ![r] = "run_get"]
            /\ UNCHANGED failure
    /\ UNCHANGED <<active, seq, now, inflight, pendDel, snapSid, needRot, oldSid, sid, done>>

(* ---- runner.Run with AutoCreateSession -------------------------------- *)

RunGet(r) ==
    /\ pc[r] = "run_get"
    /\ pc' = [pc EXCEPT ![r] = IF sid[r] \in sessions THEN "append" ELSE "run_create"]
    /\ UNCHANGED <<active, seq, now, sessions, events, inflight, pendDel,
                   snapSid, needRot, oldSid, sid, done, failure>>

RunCreate(r) ==
    /\ pc[r] = "run_create"
    /\ IF sid[r] \in sessions
       THEN /\ Fail(r, "already_exists")
            /\ UNCHANGED <<sessions, events>>
       ELSE /\ sessions' = sessions \cup {sid[r]}
            /\ events' = [events EXCEPT ![sid[r]] = 0]
            /\ pc' = [pc EXCEPT ![r] = "append"]
            /\ UNCHANGED failure
    /\ UNCHANGED <<active, seq, now, inflight, pendDel, snapSid, needRot, oldSid, sid, done>>

\* sessionService.AppendEvent: ErrNotFound if the session was deleted meanwhile
Append(r) ==
    /\ pc[r] = "append"
    /\ IF sid[r] \notin sessions
       THEN /\ Fail(r, "not_found")
            /\ UNCHANGED <<events, done>>
       ELSE /\ events' = [events EXCEPT ![sid[r]] = @ + 1]
            /\ done' = [done EXCEPT ![r] = @ + 1]
            /\ pc' = [pc EXCEPT ![r] = IF done[r] + 1 = Appends THEN "finish" ELSE "append"]
            /\ UNCHANGED failure
    /\ UNCHANGED <<active, seq, now, sessions, inflight, pendDel,
                   snapSid, needRot, oldSid, sid>>

\* RunQuery returns: `defer release()` -> releaseSession (modern only).
\* Under sessionMu: inflight--, and if it reached 0 for a pending, non-active
\* session the delete is done after unlock (next step).
Finish(r) ==
    /\ pc[r] = "finish"
    /\ IF Pinned
       THEN LET n == inflight[sid[r]] - 1
                last == n <= 0 /\ sid[r] \in pendDel /\ active.sid # sid[r]
            IN  /\ inflight' = [inflight EXCEPT ![sid[r]] = IF n < 0 THEN 0 ELSE n]
                /\ pendDel' = IF last THEN pendDel \ {sid[r]} ELSE pendDel
                /\ oldSid' = [oldSid EXCEPT ![r] = IF last THEN sid[r] ELSE NoSid]
                /\ pc' = [pc EXCEPT ![r] = IF last THEN "rel_delete" ELSE "done"]
       ELSE /\ pc' = [pc EXCEPT ![r] = "done"]
            /\ UNCHANGED <<inflight, pendDel, oldSid>>
    /\ UNCHANGED <<active, seq, now, sessions, events, snapSid, needRot, sid, done, failure>>

\* releaseSession -> deleteRotatedSession("releaseSession", ...)
ReleaseDelete(r) ==
    /\ pc[r] = "rel_delete"
    /\ DropSession(oldSid[r])
    /\ pc' = [pc EXCEPT ![r] = "done"]
    /\ UNCHANGED <<active, seq, now, inflight, pendDel, snapSid, needRot, oldSid, sid,
                   done, failure>>

\* Modern: time may pass at any point (a run longer than the idle timeout is
\* safe because the session is pinned).  "previous" was only checked with time
\* passing while no RunQuery is in flight.
Tick ==
    /\ now < MaxTime
    /\ Modern \/ \A r \in Reqs : pc[r] \in {"start", "done", "failed"}
    /\ now' = now + 1
    /\ UNCHANGED <<active, seq, sessions, events, inflight, pendDel,
                   pc, snapSid, needRot, oldSid, sid, done, failure>>

Next ==
    \/ \E r \in Reqs : Snapshot(r) \/ EventCheck(r) \/ Decide(r) \/ DeleteOld(r)
                       \/ EnsureGet(r) \/ EnsureCreate(r)
                       \/ RunGet(r) \/ RunCreate(r) \/ Append(r) \/ Finish(r) \/ ReleaseDelete(r)
    \/ Tick

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Properties                                                              *)
(***************************************************************************)

TypeOK ==
    /\ active.sid \in 0..MaxSeq
    /\ sessions \subseteq SessIds
    /\ \A r \in Reqs : failure[r] \in {"none", "already_exists", "not_found"}

\* P1: a concurrent RunQuery never fails with "session already exists".
NoAlreadyExists == \A r \in Reqs : failure[r] # "already_exists"

\* P2: a session a RunQuery is using is never deleted underneath it
\* (the failure is ErrNotFound from AppendEvent on a deleted session).
NoDeleteInUse == \A r \in Reqs : failure[r] # "not_found"

\* P4: when every RunQuery has returned, the only session left in the service
\* is the user's active one (no orphan sessions accumulate).
NoOrphanSession ==
    (\A r \in Reqs : pc[r] \in {"done", "failed"}) => sessions \subseteq {active.sid}

=============================================================================
