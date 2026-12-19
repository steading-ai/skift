-------------------------------- MODULE Locks --------------------------------
(* Two nodes, their leases, and the transactions that lock them, in the    *)
(* order the code takes the locks. README.md maps each action to the Go    *)
(* and SQL it describes.                                                   *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Txs,     \* concurrent transactions; a slot is reused once it ends
    Gens,    \* how many leases a node can accumulate
    Variant  \* "code" is the code; each other value changes one thing

CONSTANT None

Nodes == 1..2
Leases == 1..(2 * Gens)
NodeOf(l) == (l - 1) \div Gens + 1
LeasesOf(n) == {l \in Leases : NodeOf(l) = n}

(* The nodes a patch writes, in the order its operations name them. *)
Orders == {<<1>>, <<2>>, <<1, 2>>, <<2, 1>>}
Sort(ws) == IF Len(ws) = 2 /\ ws[1] > ws[2] THEN <<ws[2], ws[1]>> ELSE ws

(* What each variant changes. A row that is about a node deadlock builds on
   sorted-writes, because the code already deadlocks on opposite orders. *)
Sorted == Variant \in {"sorted-writes", "reaper-waits"}
ReaperWaits == Variant \in {"reaper-waits", "reaper-lease-first"}
Graphy == Variant = "graph-patches"
Leased == Variant = "leased-patches"

VARIABLES
    st,        \* committed status of each lease: none, live, expired or released
    pend,      \* the write a transaction has made to a lease row it holds
    nodeLock,  \* which transaction holds each node's row, or None
    rowLock,   \* which transaction holds each lease's row, or None
    graphLock, \* which transaction holds the organization's advisory lock
    tx         \* each transaction's program counter and what it has found

vars == <<st, pend, nodeLock, rowLock, graphLock, tx>>

Symmetry == Permutations(Txs)

(* kind   idle, patch, holder (heartbeat or release), claim (ClaimNode),
          next (Claim, which skips locked nodes) or reap
   pc     the statement the transaction is on, which is waiting when the lock
          it needs is held by another
   todo   the nodes a patch has still to lock, in order
   carry  the lease a patch or holder carries
   node   the node a holder or claim works on
   scan   the leases a reaper has still to try to lock the node of
   rows   the lease rows a statement has still to write
   bad    a row of the statement no longer matched, so the patch will fail
   late   leases that expired while this transaction ran: its now() is the
          time it began, so it still judges them live *)
Idle == [kind |-> "idle", pc |-> "idle", todo |-> <<>>, carry |-> None,
         node |-> None, scan |-> {}, rows |-> {},
         bad |-> FALSE, late |-> {}]

Init ==
    /\ st = [l \in Leases |-> "none"]
    /\ pend = [l \in Leases |-> "none"]
    /\ nodeLock = [n \in Nodes |-> None]
    /\ rowLock = [l \in Leases |-> None]
    /\ graphLock = None
    /\ tx = [t \in Txs |-> Idle]

-----------------------------------------------------------------------------
(* What a statement of t sees of a lease. The clock is gone, but the order
   in which transactions began and leases expired is kept: a lease that
   expired while t ran is live to t, one that expired before t began is not. *)
Unreleased(l) == st[l] \in {"live", "expired"}
LiveFor(t, l) == st[l] = "live" \/ (st[l] = "expired" /\ l \in tx[t].late)
DueFor(t, l) == st[l] = "expired" /\ l \notin tx[t].late

Held(t) == {l \in Leases : rowLock[l] = t}

Free(t) ==
    /\ nodeLock' = [n \in Nodes |-> IF nodeLock[n] = t THEN None ELSE nodeLock[n]]
    /\ rowLock' = [l \in Leases |-> IF rowLock[l] = t THEN None ELSE rowLock[l]]
    /\ pend' = [l \in Leases |-> IF rowLock[l] = t THEN "none" ELSE pend[l]]
    /\ graphLock' = IF graphLock = t THEN None ELSE graphLock

(* A crash, a rejected write, a cancelled request, a statement timeout. *)
RollBack(t) ==
    /\ Free(t)
    /\ tx' = [tx EXCEPT ![t] = Idle]
    /\ UNCHANGED st

Crashes(t) == tx[t].kind # "idle" /\ RollBack(t)

Begin(t, rec) ==
    /\ tx[t].kind = "idle"
    /\ tx' = [tx EXCEPT ![t] = rec]
    /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>

(* The time a lease runs out passes while transactions are in flight. *)
Expires(l) ==
    /\ st[l] = "live"
    /\ st' = [st EXCEPT ![l] = "expired"]
    /\ tx' = [t \in Txs |->
                IF tx[t].kind = "idle" THEN tx[t]
                ELSE [tx[t] EXCEPT !.late = @ \cup {l}]]
    /\ UNCHANGED <<pend, nodeLock, rowLock, graphLock>>

(* The lease row a write found, written once its transaction commits.
   Leaving expired takes a lease out of every late set. *)
Fresh(n) ==
    LET free == {l \in LeasesOf(n) : st[l] = "none"}
    IN IF free = {} THEN {} ELSE {CHOOSE l \in free : \A m \in free : l <= m}

Commits(t) ==
    /\ tx[t].pc = "commit"
    /\ LET written == {l \in Held(t) : pend[l] # "none"}
           created == IF tx[t].kind \in {"claim", "next"} THEN Fresh(tx[t].node) ELSE {}
       IN /\ st' = [l \in Leases |->
                IF l \in written THEN (IF pend[l] = "release" THEN "released" ELSE "live")
                ELSE IF l \in created THEN "live" ELSE st[l]]
          /\ tx' = [u \in Txs |->
                IF u = t THEN Idle ELSE [tx[u] EXCEPT !.late = @ \ written]]
    /\ Free(t)

-----------------------------------------------------------------------------
(* A patch: Apply in domain/patch.go. *)
PatchBegins(t) ==
    \E ws \in Orders,
       c \in (IF Leased THEN {} ELSE {None}) \cup {l \in Leases : st[l] = "live"} :
        Begin(t, [Idle EXCEPT !.kind = "patch", !.pc = IF Graphy THEN "graph" ELSE "lock",
                  !.todo = IF Sorted THEN Sort(ws) ELSE ws, !.carry = c])

(* lockOrganization, taken by a patch that changes an edge or a parent. *)
GraphLocked(t) ==
    /\ tx[t].kind = "patch" /\ tx[t].pc = "graph"
    /\ graphLock = None
    /\ graphLock' = t
    /\ tx' = [tx EXCEPT ![t].pc = "lock"]
    /\ UNCHANGED <<st, pend, nodeLock, rowLock>>

(* The pc a patch goes to when its fence of node n is done. *)
AfterLock(t, n, rest) ==
    IF Variant = "patch-lease-early" /\ tx[t].carry # None /\ NodeOf(tx[t].carry) = n
    THEN "settle"
    ELSE IF Variant = "patch-expire-early" \/ rest = <<>> THEN "expire"
    ELSE "lock"

(* fence: LockNode, then the node's live lease, then the node's unreleased
   lease, which is kept to be released if it had expired. *)
PatchLocks(t) ==
    /\ tx[t].kind = "patch" /\ tx[t].pc = "lock"
    /\ LET n == Head(tx[t].todo)
           rest == Tail(tx[t].todo)
           live == {l \in LeasesOf(n) : LiveFor(t, l)}
           lapsed == IF live = {} THEN {l \in LeasesOf(n) : st[l] = "expired"} ELSE {}
       IN /\ nodeLock[n] = None
          /\ live \subseteq {tx[t].carry}
          /\ nodeLock' = [nodeLock EXCEPT ![n] = t]
          /\ tx' = [tx EXCEPT ![t].todo = rest, ![t].rows = @ \cup lapsed,
                              ![t].pc = AfterLock(t, n, rest)]
    /\ UNCHANGED <<st, pend, rowLock, graphLock>>

(* expireLapsed: ExpireLeases on the leases the patch wrote past. One
   statement, so the rows are written in no particular order, and a row that
   no longer matches fails the patch after the rest have been written. *)
PatchExpires(t) ==
    /\ tx[t].kind = "patch" /\ tx[t].pc = "expire"
    /\ \/ /\ tx[t].rows = {} /\ ~tx[t].bad
          /\ tx' = [tx EXCEPT ![t].pc =
                IF tx[t].todo # <<>> THEN "lock"
                ELSE IF tx[t].carry # None /\ rowLock[tx[t].carry] # t THEN "settle"
                ELSE "commit"]
          /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
       \/ \E l \in tx[t].rows :
            \/ /\ ~DueFor(t, l)
               /\ tx' = [tx EXCEPT ![t].rows = @ \ {l}, ![t].bad = TRUE]
               /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
            \/ /\ DueFor(t, l) /\ rowLock[l] = None
               /\ rowLock' = [rowLock EXCEPT ![l] = t]
               /\ pend' = [pend EXCEPT ![l] = "release"]
               /\ tx' = [tx EXCEPT ![t].rows = @ \ {l}]
               /\ UNCHANGED <<st, nodeLock, graphLock>>

(* settleLease: the release a complete_node asked for, which needs the node
   it completed, or else the renewal: ReleaseLiveLease or ExtendLease. *)
PatchSettles(t) ==
    /\ tx[t].kind = "patch" /\ tx[t].pc = "settle"
    /\ LET c == tx[t].carry
           early == Variant = "patch-lease-early" /\ nodeLock[NodeOf(c)] = t
           ends == IF nodeLock[NodeOf(c)] = t THEN {"renew", "release"} ELSE {"renew"}
       IN /\ LiveFor(t, c) /\ rowLock[c] = None
          /\ rowLock' = [rowLock EXCEPT ![c] = t]
          /\ \E w \in ends :
                /\ early => w = "release"
                /\ pend' = [pend EXCEPT ![c] = w]
          /\ tx' = [tx EXCEPT ![t].pc =
                IF ~early THEN "commit"
                ELSE IF tx[t].todo # <<>> THEN "lock"
                ELSE "expire"]
    /\ UNCHANGED <<st, nodeLock, graphLock>>

-----------------------------------------------------------------------------
(* Heartbeat and Release: leaseOp in domain/lease.go. *)
HolderBegins(t) ==
    \E l \in Leases : st[l] = "live" /\
        Begin(t, [Idle EXCEPT !.kind = "holder", !.carry = l, !.node = NodeOf(l),
                  !.pc = IF Variant = "heartbeat-lease-first" THEN "write" ELSE "lock"])

(* LockNode, then the lease is read again under the lock. *)
HolderLocks(t) ==
    /\ tx[t].kind = "holder" /\ tx[t].pc = "lock"
    /\ nodeLock[tx[t].node] = None
    /\ LiveFor(t, tx[t].carry)
    /\ nodeLock' = [nodeLock EXCEPT ![tx[t].node] = t]
    /\ tx' = [tx EXCEPT ![t].pc = IF Variant = "heartbeat-lease-first" THEN "commit" ELSE "write"]
    /\ UNCHANGED <<st, pend, rowLock, graphLock>>

(* RenewLease or ReleaseLiveLease. *)
HolderWrites(t) ==
    /\ tx[t].kind = "holder" /\ tx[t].pc = "write"
    /\ LiveFor(t, tx[t].carry) /\ rowLock[tx[t].carry] = None
    /\ rowLock' = [rowLock EXCEPT ![tx[t].carry] = t]
    /\ \E w \in {"renew", "release"} : pend' = [pend EXCEPT ![tx[t].carry] = w]
    /\ tx' = [tx EXCEPT ![t].pc = IF Variant = "heartbeat-lease-first" THEN "lock" ELSE "commit"]
    /\ UNCHANGED <<st, nodeLock, graphLock>>

-----------------------------------------------------------------------------
(* ClaimNode, which waits for the node, and Claim, which skips a node
   another transaction holds: domain/claim_node.go and lease.go. *)
ClaimBegins(t) ==
    \E n \in Nodes :
        Begin(t, [Idle EXCEPT !.kind = "claim", !.node = n,
                  !.pc = IF Variant = "claim-lease-first" THEN "expire" ELSE "lock"])

NextBegins(t) ==
    Begin(t, [Idle EXCEPT !.kind = "next", !.pc = "skip"])

ClaimLocks(t) ==
    /\ tx[t].kind = "claim" /\ tx[t].pc = "lock"
    /\ nodeLock[tx[t].node] = None
    /\ nodeLock' = [nodeLock EXCEPT ![tx[t].node] = t]
    /\ tx' = [tx EXCEPT ![t].pc = IF Variant = "claim-lease-first" THEN "commit" ELSE "expire"]
    /\ UNCHANGED <<st, pend, rowLock, graphLock>>

(* LockNextReady: FOR UPDATE SKIP LOCKED never waits. *)
NextSkips(t) ==
    /\ tx[t].kind = "next" /\ tx[t].pc = "skip"
    /\ \E n \in Nodes :
        /\ nodeLock[n] = None
        /\ nodeLock' = [nodeLock EXCEPT ![n] = t]
        /\ tx' = [tx EXCEPT ![t].node = n, ![t].pc = "expire"]
    /\ UNCHANGED <<st, pend, rowLock, graphLock>>

(* expireOn: ExpireLeasesForNode on the node's unreleased lease, then the
   readiness recheck, which fails the claim while a lease is live. *)
ClaimExpires(t) ==
    /\ tx[t].kind \in {"claim", "next"} /\ tx[t].pc = "expire"
    /\ LET n == tx[t].node
           after == IF Variant = "claim-lease-first" THEN "lock" ELSE "commit"
       IN \/ /\ \A l \in LeasesOf(n) : ~Unreleased(l)
             /\ tx' = [tx EXCEPT ![t].pc = after]
             /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
          \/ \E l \in LeasesOf(n) :
               /\ DueFor(t, l) /\ rowLock[l] = None
               /\ rowLock' = [rowLock EXCEPT ![l] = t]
               /\ pend' = [pend EXCEPT ![l] = "release"]
               /\ tx' = [tx EXCEPT ![t].pc = after]
               /\ UNCHANGED <<st, nodeLock, graphLock>>

-----------------------------------------------------------------------------
(* The reaper: ExpireLeases and ListExpiredLeases. *)
ReaperBegins(t) ==
    LET due == {l \in Leases : st[l] = "expired"}
    IN /\ due # {}
       /\ Begin(t, [Idle EXCEPT !.kind = "reap", !.scan = due,
                    !.rows = IF Variant = "reaper-lease-first" THEN due ELSE {},
                    !.pc = IF Variant = "reaper-lease-first" THEN "update" ELSE "scan"])

(* The node of each expired lease, in order: skipped when another transaction
   holds it, or waited for in the variants. *)
ReaperScans(t) ==
    /\ tx[t].kind = "reap" /\ tx[t].pc = "scan"
    /\ \/ /\ tx[t].scan = {}
          /\ tx' = [tx EXCEPT ![t].pc = IF Variant = "reaper-lease-first" THEN "commit" ELSE "update"]
          /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
       \/ \E l \in tx[t].scan :
            LET n == NodeOf(l) IN
            \/ /\ ~ReaperWaits /\ nodeLock[n] # None
               /\ tx' = [tx EXCEPT ![t].scan = @ \ {l}]
               /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
            \/ /\ nodeLock[n] = None
               /\ nodeLock' = [nodeLock EXCEPT ![n] = t]
               /\ tx' = [tx EXCEPT ![t].scan = @ \ {l},
                                   ![t].rows = IF Variant = "reaper-lease-first" THEN @ ELSE @ \cup {l}]
               /\ UNCHANGED <<st, pend, rowLock, graphLock>>

(* ExpireLeases on the leases whose nodes it holds: a row that is no longer
   expired is left alone. *)
ReaperUpdates(t) ==
    /\ tx[t].kind = "reap" /\ tx[t].pc = "update"
    /\ \/ /\ tx[t].rows = {}
          /\ tx' = [tx EXCEPT ![t].pc = IF Variant = "reaper-lease-first" THEN "scan" ELSE "commit"]
          /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
       \/ \E l \in tx[t].rows :
            \/ /\ ~DueFor(t, l)
               /\ tx' = [tx EXCEPT ![t].rows = @ \ {l}]
               /\ UNCHANGED <<st, pend, nodeLock, rowLock, graphLock>>
            \/ /\ DueFor(t, l) /\ rowLock[l] = None
               /\ rowLock' = [rowLock EXCEPT ![l] = t]
               /\ pend' = [pend EXCEPT ![l] = "release"]
               /\ tx' = [tx EXCEPT ![t].rows = @ \ {l}]
               /\ UNCHANGED <<st, nodeLock, graphLock>>

-----------------------------------------------------------------------------
Next ==
    \/ \E l \in Leases : Expires(l)
    \/ \E t \in Txs :
        \/ PatchBegins(t) \/ HolderBegins(t) \/ ClaimBegins(t) \/ NextBegins(t)
        \/ ReaperBegins(t)
        \/ GraphLocked(t) \/ PatchLocks(t) \/ PatchExpires(t) \/ PatchSettles(t)
        \/ HolderLocks(t) \/ HolderWrites(t)
        \/ ClaimLocks(t) \/ NextSkips(t) \/ ClaimExpires(t)
        \/ ReaperScans(t) \/ ReaperUpdates(t)
        \/ Commits(t) \/ Crashes(t)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Who each transaction waits for. A transaction waits when every lock its
   statement could take next is held by another transaction. *)
NodeBlockers(t, N) ==
    IF N # {} /\ \A n \in N : nodeLock[n] \notin {None, t}
    THEN {nodeLock[n] : n \in N} ELSE {}

\* A row that no longer matches is passed over, not waited for.
DueBlockers(t, S) ==
    IF S # {} /\ \A l \in S : DueFor(t, l) /\ rowLock[l] \notin {None, t}
    THEN {rowLock[l] : l \in S} ELSE {}

LiveBlockers(t, S) ==
    IF S # {} /\ \A l \in S : LiveFor(t, l) /\ rowLock[l] \notin {None, t}
    THEN {rowLock[l] : l \in S} ELSE {}

GraphWaits(t) ==
    IF tx[t].kind = "patch" /\ tx[t].pc = "graph" /\ graphLock \notin {None, t}
    THEN {graphLock} ELSE {}

NodeWaits(t) ==
    LET r == tx[t] IN
    CASE r.kind = "patch" /\ r.pc = "lock" -> NodeBlockers(t, {Head(r.todo)})
      [] r.kind \in {"holder", "claim"} /\ r.pc = "lock" -> NodeBlockers(t, {r.node})
      [] r.kind = "reap" /\ r.pc = "scan" /\ ReaperWaits ->
            NodeBlockers(t, {NodeOf(l) : l \in r.scan})
      [] OTHER -> {}

LeaseWaits(t) ==
    LET r == tx[t] IN
    CASE r.kind = "patch" /\ r.pc = "expire" -> DueBlockers(t, r.rows)
      [] r.kind = "patch" /\ r.pc = "settle" -> LiveBlockers(t, {r.carry})
      [] r.kind = "holder" /\ r.pc = "write" -> LiveBlockers(t, {r.carry})
      [] r.kind \in {"claim", "next"} /\ r.pc = "expire" ->
            DueBlockers(t, {l \in LeasesOf(r.node) : Unreleased(l)})
      [] r.kind = "reap" /\ r.pc = "update" -> DueBlockers(t, r.rows)
      [] OTHER -> {}

Waits(t) == GraphWaits(t) \cup NodeWaits(t) \cup LeaseWaits(t)
Edges == UNION {{<<t, u>> : u \in Waits(t)} : t \in Txs}

Compose(R, S) == UNION {{<<x[1], y[2]>> : y \in {z \in S : z[1] = x[2]}} : x \in R}
\* Paths of up to four edges, enough for four transactions.
Reach == LET one == Edges
             two == one \cup Compose(one, one)
         IN two \cup Compose(two, two)

-----------------------------------------------------------------------------
(* No transaction waits, directly or through others, for a lock it holds. *)
NoDeadlock == \A t \in Txs : <<t, t>> \notin Reach

(* No such cycle runs through a wait on a lease row. *)
NoLeaseDeadlock ==
    \A t \in Txs : \A u \in LeaseWaits(t) : <<u, t>> \notin Reach

(* A transaction that holds a lease row never waits for a node row. *)
NoNodeWaitUnderLease ==
    \A t \in Txs : NodeWaits(t) # {} => Held(t) = {}

(* Not a rule. It fails in the code, which shows that transactions do wait
   on lease rows and that NoLeaseDeadlock does not hold for want of waits. *)
NoLeaseWait == \A t \in Txs : LeaseWaits(t) = {}

(* A node never has two unreleased leases. *)
OneLeasePerNode ==
    \A n \in Nodes : Cardinality({l \in LeasesOf(n) : Unreleased(l)}) <= 1
=============================================================================
