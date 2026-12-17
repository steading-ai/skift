------------------------------- MODULE Leases -------------------------------
(* One node, its leases, and the transactions that write under them.       *)
(* SKILL.md maps each action to the Go and SQL it describes.               *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Txs,        \* concurrent transactions; a slot is reused once it ends
    MaxTime,    \* the clock runs from 0 to this
    TTL,        \* how far a claim or a renewal moves expires_at
    MaxLeases,  \* how many attempts the node can accumulate
    Variant     \* "code" is the code; each other value changes one thing

VARIABLES
    now,      \* the real clock
    lease,    \* committed rows of leases, oldest first
    nodeLock, \* which transaction holds the node's row, or None
    rowLock,  \* which transaction holds each lease's row, or None
    tx,       \* each transaction's progress and uncommitted write
    judgedDead,  \* leases a committed write without a lease found expired
    lateWrite,   \* a write committed under a lease already replaced
    revivedWrite \* a write committed under a lease in judgedDead

vars == <<now, lease, nodeLock, rowLock, tx, judgedDead, lateWrite, revivedWrite>>

CONSTANT None
Ids == 1..MaxLeases
Idle == [op |-> "idle", pc |-> "idle", start |-> 0, id |-> 0,
         write |-> "nothing", dead |-> {}]
Symmetry == Permutations(Txs)

Init ==
    /\ now = 0
    /\ lease = <<>>
    /\ nodeLock = None
    /\ rowLock = [i \in Ids |-> None]
    /\ tx = [t \in Txs |-> Idle]
    /\ judgedDead = {}
    /\ lateWrite = FALSE
    /\ revivedWrite = FALSE

(* What SQL now() returns inside t: the time t began, at every statement. *)
SqlNow(t) == IF Variant = "clock-timestamp" THEN now ELSE tx[t].start

Unreleased == {i \in DOMAIN lease : ~lease[i].released}
Live(i, at) == i \in Unreleased /\ lease[i].expires > at
Expired(i, at) == i \in Unreleased /\ lease[i].expires <= at

ghosts == <<judgedDead, lateWrite, revivedWrite>>
Goto(t, pc) == tx' = [tx EXCEPT ![t].pc = pc]

RollBack(t) ==
    /\ tx' = [tx EXCEPT ![t] = Idle]
    /\ nodeLock' = IF nodeLock = t THEN None ELSE nodeLock
    /\ rowLock' = [i \in Ids |-> IF rowLock[i] = t THEN None ELSE rowLock[i]]
    /\ UNCHANGED <<now, lease, ghosts>>

Tick == now < MaxTime /\ now' = now + 1
        /\ UNCHANGED <<lease, nodeLock, rowLock, tx, ghosts>>

Start(t, op, id, pc) ==
    /\ tx[t] = Idle
    /\ tx' = [tx EXCEPT ![t] = [Idle EXCEPT !.op = op, !.pc = pc, !.start = now, !.id = id]]
    /\ UNCHANGED <<now, lease, nodeLock, rowLock, ghosts>>

ClaimBegins(t) == Start(t, "claim", 0, "lock")
WriteWithoutLeaseBegins(t) == Start(t, "bare", 0, "lock")
ReaperBegins(t) == Start(t, "reap", 0, "lock")
(* Heartbeat, release, or a patch on the leased node. *)
HolderWriteBegins(t) ==
    \E i \in DOMAIN lease : Live(i, now) /\ Start(t, "holder", i, "lock")
(* A patch that carries the lease and writes only other nodes. *)
PatchElsewhereBegins(t) ==
    \E i \in DOMAIN lease : Live(i, now)
        /\ Start(t, "elsewhere", i, "settle")

NodeLocked(t) ==
    /\ tx[t].pc = "lock"
    /\ \/ nodeLock = None /\ nodeLock' = t
       \/ Variant = "no-node-lock" /\ UNCHANGED nodeLock
    /\ tx' = [tx EXCEPT
         ![t].pc = CASE tx[t].op \in {"claim", "reap"} -> "expire"
                     [] OTHER -> "fence"]
    /\ UNCHANGED <<now, lease, rowLock, ghosts>>

FenceChecked(t) ==
    /\ tx[t].pc = "fence"
    /\ LET live == {i \in DOMAIN lease : Live(i, SqlNow(t))} IN
       IF live \subseteq {tx[t].id}
       THEN /\ IF tx[t].op = "bare"
               THEN tx' = [tx EXCEPT
                      ![t].pc = IF Variant = "release-expired" THEN "release" ELSE "commit",
                      ![t].dead = Unreleased]
               ELSE Goto(t, "settle")
            /\ UNCHANGED <<now, lease, nodeLock, rowLock, ghosts>>
       ELSE RollBack(t)

(* Only in the release-expired variant: the write releases the lease it found
   expired, or is refused if the lease was renewed since. *)
ExpiredLeaseReleased(t) ==
    /\ tx[t].pc = "release"
    /\ LET due == {i \in tx[t].dead : Expired(i, SqlNow(t))} IN
       IF \E i \in tx[t].dead : Live(i, SqlNow(t))
       THEN RollBack(t)
       ELSE IF due = {}
       THEN Goto(t, "commit") /\ UNCHANGED <<now, lease, nodeLock, rowLock, ghosts>>
       ELSE \E i \in due :
            /\ rowLock[i] = None
            /\ rowLock' = [rowLock EXCEPT ![i] = t]
            /\ tx' = [tx EXCEPT ![t].pc = "commit", ![t].write = "release", ![t].id = i]
            /\ UNCHANGED <<now, lease, nodeLock, ghosts>>

(* UPDATE leases ... WHERE id = L AND released_at IS NULL AND expires_at > now().
   A row another transaction has written is waited for, then judged again. *)
LeaseWritten(t) ==
    /\ tx[t].pc = "settle"
    /\ LET i == tx[t].id IN
       IF Live(i, SqlNow(t)) \/ Variant = "no-lease-fence"
       THEN /\ rowLock[i] = None
            /\ rowLock' = [rowLock EXCEPT ![i] = t]
            /\ \E w \in (IF tx[t].op = "holder" THEN {"renew", "release"} ELSE {"renew"}) :
                 tx' = [tx EXCEPT ![t].pc = "commit", ![t].write = w]
            /\ UNCHANGED <<now, lease, nodeLock, ghosts>>
       ELSE RollBack(t)

StaleLeaseExpired(t) ==
    /\ tx[t].pc = "expire"
    /\ LET due == {i \in DOMAIN lease : Expired(i, SqlNow(t))}
           next == IF tx[t].op = "reap" THEN "commit" ELSE "recheck" IN
       IF due = {}
       THEN IF tx[t].op = "reap"
            THEN RollBack(t)
            ELSE Goto(t, next) /\ UNCHANGED <<now, lease, nodeLock, rowLock, ghosts>>
       ELSE \E i \in due :
            /\ rowLock[i] = None
            /\ rowLock' = [rowLock EXCEPT ![i] = t]
            /\ tx' = [tx EXCEPT ![t].pc = next, ![t].write = "release", ![t].id = i]
            /\ UNCHANGED <<now, lease, nodeLock, ghosts>>

ReadinessRechecked(t) ==
    /\ tx[t].pc = "recheck"
    /\ IF \/ \A i \in DOMAIN lease : Live(i, SqlNow(t)) => i = tx[t].id
          \/ Variant = "no-recheck"
       THEN Goto(t, "commit") /\ UNCHANGED <<now, lease, nodeLock, rowLock, ghosts>>
       ELSE RollBack(t)

Commits(t) ==
    /\ tx[t].pc = "commit"
    /\ tx[t].op = "claim" => Len(lease) < MaxLeases
    /\ LET i == tx[t].id
           written == CASE tx[t].write = "release" -> [lease EXCEPT ![i].released = TRUE]
                        [] tx[t].write = "renew" -> [lease EXCEPT ![i].expires = now + TTL]
                        [] OTHER -> lease
           byHolder == tx[t].op \in {"holder", "elsewhere"} IN
       /\ lease' = IF tx[t].op = "claim"
                   THEN Append(written, [expires |-> now + TTL, released |-> FALSE])
                   ELSE written
       /\ judgedDead' = judgedDead \cup tx[t].dead
       /\ lateWrite' = (lateWrite \/ (byHolder /\ i < Len(lease)))
       /\ revivedWrite' = (revivedWrite \/ (byHolder /\ i \in judgedDead))
    /\ tx' = [tx EXCEPT ![t] = Idle]
    /\ nodeLock' = IF nodeLock = t THEN None ELSE nodeLock
    /\ rowLock' = [i \in Ids |-> IF rowLock[i] = t THEN None ELSE rowLock[i]]
    /\ UNCHANGED now

(* A crash, a cancelled request, a statement timeout. *)
Crashes(t) == tx[t] /= Idle /\ RollBack(t)

Next ==
    \/ Tick
    \/ \E t \in Txs :
        \/ ClaimBegins(t) \/ HolderWriteBegins(t) \/ PatchElsewhereBegins(t)
        \/ WriteWithoutLeaseBegins(t) \/ ReaperBegins(t)
        \/ NodeLocked(t) \/ FenceChecked(t) \/ LeaseWritten(t)
        \/ ExpiredLeaseReleased(t)
        \/ StaleLeaseExpired(t) \/ ReadinessRechecked(t)
        \/ Commits(t) \/ Crashes(t)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* A node never has two unreleased leases, even without leases_live_idx. *)
OneLeasePerNode == Cardinality(Unreleased) <= 1

(* Once a node is claimed again, no write lands under the earlier lease. *)
NoWriteAfterReclaim == ~lateWrite

(* Once a write has gone ahead because a lease had expired, no write lands
   under that lease. *)
ExpiryIsFinal == ~revivedWrite
=============================================================================
