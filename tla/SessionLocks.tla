------------------------------ MODULE SessionLocks ------------------------------
(***************************************************************************)
(* Model of FirestoreSessionService.lockSession (internal/memory/          *)
(* memory.go): a per-session reference-counted mutex stored in            *)
(* s.sessionLocks, guarded by s.locksMu.                                   *)
(*                                                                         *)
(* Several goroutines (Threads) repeatedly run                             *)
(*     unlock := s.lockSession(app, user, sid); ...; unlock()              *)
(* on the SAME session key.  One action = one atomic step: a block under   *)
(* s.locksMu, or entry.mu.Lock() / entry.mu.Unlock().                      *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Threads,     \* goroutines calling Create/Get/Delete/AppendEvent
    Rounds,      \* lock/unlock cycles each goroutine performs
    Variant      \* "current" | "no_cleanup" | "no_refcount"

MaxEntries == Cardinality(Threads) * Rounds

NoEntry == 0
NoThread == "none"

VARIABLES
    mapEntry,  \* s.sessionLocks[key]: entry id, or NoEntry when absent
    nextEntry, \* allocator for new &sessionLockEntry{}
    refs,      \* entry.refs
    holder,    \* thread that holds entry.mu, or NoThread
    pc,        \* per thread program counter
    mine,      \* entry captured by the thread
    cycles     \* completed lock/unlock cycles

vars == <<mapEntry, nextEntry, refs, holder, pc, mine, cycles>>

Entries == 1..MaxEntries

Init ==
    /\ mapEntry = NoEntry
    /\ nextEntry = 1
    /\ refs = [e \in Entries |-> 0]
    /\ holder = [e \in Entries |-> NoThread]
    /\ pc = [t \in Threads |-> "idle"]
    /\ mine = [t \in Threads |-> NoEntry]
    /\ cycles = [t \in Threads |-> 0]

\* locksMu.Lock(); entry, ok := map[key]; if !ok { create; store }; entry.refs++
Register(t) ==
    /\ pc[t] = "idle"
    /\ cycles[t] < Rounds
    /\ IF mapEntry = NoEntry
       THEN /\ nextEntry <= MaxEntries
            /\ mapEntry' = nextEntry
            /\ nextEntry' = nextEntry + 1
            /\ mine' = [mine EXCEPT ![t] = nextEntry]
            /\ refs' = [refs EXCEPT ![nextEntry] = @ + 1]
       ELSE /\ mine' = [mine EXCEPT ![t] = mapEntry]
            /\ refs' = [refs EXCEPT ![mapEntry] = @ + 1]
            /\ UNCHANGED <<mapEntry, nextEntry>>
    /\ pc' = [pc EXCEPT ![t] = "acquire"]
    /\ UNCHANGED <<holder, cycles>>

\* locksMu.Unlock(); entry.mu.Lock()  -- blocks while another goroutine holds it
Acquire(t) ==
    /\ pc[t] = "acquire"
    /\ holder[mine[t]] = NoThread
    /\ holder' = [holder EXCEPT ![mine[t]] = t]
    /\ pc' = [pc EXCEPT ![t] = "critical"]
    /\ UNCHANGED <<mapEntry, nextEntry, refs, mine, cycles>>

\* returned unlock(): entry.mu.Unlock()
Release(t) ==
    /\ pc[t] = "critical"
    /\ holder' = [holder EXCEPT ![mine[t]] = NoThread]
    /\ pc' = [pc EXCEPT ![t] = "cleanup"]
    /\ UNCHANGED <<mapEntry, nextEntry, refs, mine, cycles>>

\* locksMu.Lock(); entry.refs--; if entry.refs == 0 && map[key] == entry { delete }
Cleanup(t) ==
    /\ pc[t] = "cleanup"
    /\ LET e == mine[t]
           n == refs[e] - 1
       IN  /\ refs' = [refs EXCEPT ![e] = n]
           /\ mapEntry' =
                CASE Variant = "no_cleanup" -> mapEntry
                  [] Variant = "no_refcount" -> IF mapEntry = e THEN NoEntry ELSE mapEntry
                  [] OTHER -> IF n = 0 /\ mapEntry = e THEN NoEntry ELSE mapEntry
    /\ pc' = [pc EXCEPT ![t] = IF cycles[t] + 1 = Rounds THEN "end" ELSE "idle"]
    /\ cycles' = [cycles EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<nextEntry, holder, mine>>

Next == \E t \in Threads : Register(t) \/ Acquire(t) \/ Release(t) \/ Cleanup(t)

Spec == Init /\ [][Next]_vars

\* P3a: two goroutines never hold the lock of the same session key at once.
MutualExclusion ==
    \A t1, t2 \in Threads : (t1 # t2 /\ pc[t1] = "critical") => pc[t2] # "critical"

\* P3b: once every goroutine is finished, s.sessionLocks is empty (no leak).
LockMapEmptyAtRest ==
    (\A t \in Threads : pc[t] = "end") => mapEntry = NoEntry

=============================================================================
