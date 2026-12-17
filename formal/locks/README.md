# Locks

A TLA+ model of the order in which skift's writers take locks: every order in which up to three concurrent transactions can take the row of a node, the row of a lease and the organization's graph lock, wait for one another, and crash at any step. [`internal/domain/lock_order_test.go`](../../internal/domain/lock_order_test.go) replays the crossings someone thought of against PostgreSQL. This checks all of them inside its bounds, and says whether any ends in a deadlock.

[The lease model](../leases/README.md) covers one node's lease protocol with a clock. This one drops the clock, because a deadlock depends on the order locks are taken and not on the time, and takes two nodes, because a cycle needs two things to wait on. The clock is kept only as far as it decides which transactions judge a lease live, see [Simplified](#simplified).

Run it with `formal/check.sh locks`, or `formal/check.sh --drift locks` for the digest alone. [The guide to the formal models](../README.md) has the layout, and what to do when the covered code changes.

Last in sync: the change that added `set_entry` and `remove_entry`, which lock entry rows before any lease, see [Left out](#left-out), and the `ListEntries` read, which locks nothing, files `db95aa30cc9a1bb20a694c44cef7817b5c747c4c`

## What it checks

| Rule | In plain words | If it breaks | Today |
|---|---|---|---|
| `NoLeaseDeadlock` | No cycle of transactions waiting for one another runs through a wait on a lease row | PostgreSQL ends a heartbeat, release, claim, reap or patch with `deadlock detected` (SQLSTATE 40P01), and a worker's write that should have worked fails | Holds |
| `NoNodeWaitUnderLease` | A transaction that holds a lease's row never waits for a node's row | The first half of a lease deadlock, since the other side then waits for the lease | Holds |
| `NoDeadlock` | No cycle of waiting transactions at all | Any writer can be ended with a deadlock error | Breaks, for two patches that name the same nodes in opposite orders |
| `OneLeasePerNode` | A node never has two unreleased leases, even without `leases_live_idx` behind it | Two agents do the same work | Holds |

`code` in `checks` is the code as it stands, checked for the rules it keeps. The row that shows the rule it breaks is `opposite-order`. Every other row changes one thing and expects a rule to break, apart from `sorted-writes` and `graph-patches`, which expect `NoDeadlock` to hold, and `lease-waits`, which is not a rule.

| Row | What it changes | Expected | Why |
|---|---|---|---|
| `reclaim` | Two leases per node instead of one, so a node can be claimed again | Holds | The only row where `OneLeasePerNode` can fail, since one lease per node cannot be two. It also keeps the lock rules over a claim that replaces an expired lease |
| `lease-waits` | Nothing, but it checks `NoLeaseWait`, which says no transaction waits on a lease row | `NoLeaseWait` | Shows that waits on lease rows do happen, so `NoLeaseDeadlock` does not hold for want of one. A heartbeat waits for a patch that renews the lease without locking its node |
| `opposite-order` | Nothing | `NoDeadlock` | Two patches write nodes 1 and 2 in opposite orders. Each holds one node and waits for the other |
| `opposite-order-leased` | Every patch carries a lease | `NoDeadlock` | The same cycle with a lease, as `docs/domain-model.md` says, here two patches under one lease |
| `sorted-writes` | A patch locks its write set in node order before writing | Holds | The cheap fix for `opposite-order`, and nothing else breaks |
| `graph-patches` | Every patch takes the graph lock first, as one does that changes an edge or a parent | Holds | Such patches take turns, so they never deadlock with one another however their nodes are ordered |
| `patch-lease-early` | A patch writes its lease where `complete_node` runs, before it locks the next node, as before #201 | `NoLeaseDeadlock` | A patch completes node 1 and releases its lease, then waits for node 2. A second patch holds node 2, carries that lease and waits to renew it |
| `patch-expire-early` | A patch releases an expired lease as it fences the node, before it locks the next, instead of last as #212 does | `NoLeaseDeadlock` | A patch releases the lease of node 1, then waits for node 2. A second patch holds node 2 and carries that lease |
| `heartbeat-lease-first` | A heartbeat writes the lease before it locks the node, the order #201 removed | `NoLeaseDeadlock` | The heartbeat holds the lease and waits for the node. A patch on that node holds it and waits to renew the lease |
| `claim-lease-first` | `ClaimNode` releases a stale lease before it locks the node, instead of holding no lease while it waits | `NoLeaseDeadlock` | The claim holds the stale lease and waits for the node. A patch on the node holds it and waits to release the same lease |
| `reaper-lease-first` | The reaper releases the expired leases and then waits for their nodes, as before #201 | `NoLeaseDeadlock` | The reaper holds the lease and waits for the node, while a transaction holding that node waits for the lease. TLC's shortest trace has a patch holding the node; a claim holding it reaches the same cycle |
| `reaper-waits` | The reaper waits for a node instead of skipping it, on top of `sorted-writes` | `NoDeadlock` | The reaper holds node 2 and waits for node 1. A patch holds node 1 and waits for node 2, though it locked its nodes in order |

`patch-lease-early`, `heartbeat-lease-first` and `reaper-lease-first` are the orders #201 removed, and `patch-expire-early` is the order #212 avoided. `claim-lease-first` is not a past bug: the doc says `ClaimNode` "holds no lease while it waits", and this is what happens if it does. Before #201 the wait for the node was the foreign key check of an event insert against a `FOR UPDATE` lock, and the model treats it as the wait for the node that it was.

## What it covers

| Action in `Locks.tla` | Code |
|---|---|
| `PatchBegins` | `Apply` in `domain/patch.go`, and the operations that fence a node or settle a lease through it, in `domain/complete.go`, `domain/hold.go`, `domain/artifact.go` and `domain/usage.go`: a patch that writes one or two existing nodes in the order its operations name them, with or without a lease. Filing a child under a node (`createNode`) and adding a blocker to it (`link`) are patches that write that node |
| `GraphLocked` | `mutatesWaits` and `lockOrganization` in `domain/patch.go`, and `LockNamespaced` in `queries/locks.sql` |
| `PatchLocks` | `fence` in `domain/patch.go`: `LockNode` in `queries/nodes.sql`, then `NodeLiveLease`, then `noteLapsed` |
| `PatchExpires` | `expireLapsed` in `domain/patch.go` and `ExpireLeases` in `queries/leases.sql` |
| `PatchSettles` | `settleLease` in `domain/patch.go`, with `ExtendLease` and `ReleaseLiveLease` in `queries/leases.sql`. A patch that carries a lease but writes only other nodes reaches it without locking the leased node |
| `HolderBegins`, `HolderLocks`, `HolderWrites` | `Heartbeat`, `Release` and `leaseOp` in `domain/lease.go`: the lease is read, the node locked, the lease read again, then `RenewLease` or `ReleaseLiveLease` |
| `ClaimBegins`, `ClaimLocks`, `ClaimExpires` | `ClaimNode` and `claimNodeOnce` in `domain/claim_node.go`, which wait for the node, then `expireOn` and `ExpireLeasesForNode` in `domain/lease.go`. This is the `Claim` RPC |
| `NextBegins`, `NextSkips`, `ClaimExpires` | The domain function `Claim` (behind the `ClaimNext` RPC) and `claimOnce` in `domain/lease.go`, which select the node with `LockNextReady` in `store/ready.go`, `FOR UPDATE SKIP LOCKED`, then `expireOn`. This is the `ClaimNext` RPC |
| `ReaperBegins`, `ReaperScans`, `ReaperUpdates` | `Reap` in `domain/reap.go` and `ExpireLeases` in `domain/lease.go`: `ListExpiredLeases` in `queries/leases.sql` locks each expired lease's node with `SKIP LOCKED`, then `ExpireLeases` writes the leases |
| `Expires` | The time a lease's `expires_at` passes, which no statement does |
| `Commits`, `Crashes` | `WithTx` in `store/store.go`, which commits or rolls back, and every error, cancelled request and statement timeout |
| `Commits`, for a claim | `CreateLease`, a new row that only another insert for the same node could wait on, and the node's row lock rules that out |

A transaction is waiting when the lock its next statement needs is held by another. Each statement is one step, or several steps in any order for an `UPDATE` that matches several rows, so the model can stop between the locks of one statement as PostgreSQL can. A write becomes visible at `Commits`. `NoDeadlock` is a cycle in who waits for whom, which is what PostgreSQL's detector looks for.

## Bounds

Two nodes, whose leases a claim creates, and no clock. `code` and `sorted-writes` run three concurrent transactions and one lease per node. `reclaim` runs two transactions and two leases per node. The other rows run two transactions and one lease per node. A transaction is a patch of one or two nodes, a heartbeat or release, a claim of a named node, a claim of the next node, or a reaper run. A pass says nothing beyond these bounds.

## Simplified

- **Time.** A transaction judges a lease by the time it began, and PostgreSQL's `now()` does not move inside it. The model keeps what that decides and nothing else. A lease is live, expired or released, a lease can run out at any time, and every transaction in flight at that moment records it in `late`, so it still judges the lease live. Without this, TLC reports a deadlock between two patches that each carry a lease the other found expired. That needs each to have begun before the other, which no clock allows.
- **One lock per row.** A node's row is one exclusive lock. `FOR UPDATE`, `FOR NO KEY UPDATE` and `FOR KEY SHARE` are not told apart, see [Left out](#left-out).
- **A statement that waits and then finds its row changed** is judged again on the committed row, as PostgreSQL does for an `UPDATE`. A row that does not match is passed over and never waited for.
- **The write set** of a patch is its nodes in the order its operations name them. A patch that drops with a cascade finds its nodes while it runs, and the model does not.
- **Rejections** such as `ErrLeaseRequired` and `ErrLeaseMismatch` are a guard on the step, which leaves the transaction where a crash would.
- **The graph lock** is taken only in `graph-patches`. A transaction that waits for it holds nothing but its idempotency key row, so it cannot be in a cycle, and leaving it out of the other rows only allows more.
- **The reaper's page** is ignored, and so is the expiry order of the leases it scans.
- **`ClaimNext`** takes any node that is not locked, which is everything `SKIP LOCKED` allows.

## Left out

- **Other rows a writer locks.** The idempotency key, which only a retry of the same request waits for, the project's node number counter, the claim cursor, a blob an artifact is attached to, and a comment. None is taken after a lease row, so none changes `NoLeaseDeadlock`, but a blob or a cursor can add deadlocks of their own to `NoDeadlock`.
- **Entries.** `setEntry` and `removeEntry` in `domain/entry.go` lock the row of each entry they write, in the order the patch names them, and lock no node. They run before the patch writes any lease, so no transaction waits for an entry while it holds a lease row, and `NoLeaseDeadlock` is unaffected. Two patches that set the same two entries in opposite orders deadlock each other, as two patches that write the same two nodes do: replayed through `Apply`, PostgreSQL ends one with `deadlock detected`. The model does not have these rows, so `NoDeadlock` says nothing about them.
- **The projects lock.** `lockProjects` in `domain/project.go` takes an advisory lock (`skift:projects`) first in project creation, to serialize slug allocation. Project creation locks no node and no lease, so it takes no part in a cycle through one, and the file is covered so that a change to it is read against this model.
- **`FOR KEY SHARE` against `FOR UPDATE`.** A comment, an edge or an event that references a node waits for `ClaimNext`'s `FOR UPDATE`, and no other lock. `ClaimNext` waits for no node, and the lease row it can wait for is held only by a writer at the end of its transaction, so the wait ends. That is read from the code and not checked. The change of `LockNode` from `FOR UPDATE` to `FOR NO KEY UPDATE` in #201 is checked by `internal/domain/lock_order_test.go` alone.
- **The statement timeout and `deadlock_timeout`.** A long wait that ends in a timeout is not a deadlock.
- **Whether a lease's writes are right.** `internal/domain/expired_lease_test.go` and [the lease model](../leases/README.md) cover that: fencing, expiry and reclaiming.

## What it found

The doc's promise holds. `docs/domain-model.md` says a transaction that holds a lease's row never waits for a node's row, so PostgreSQL never ends a heartbeat, release, claim, reap or patch as a deadlock victim on a lease. `NoLeaseDeadlock` and `NoNodeWaitUnderLease` hold in `code` and `reclaim`. Each of the orders #201 and #212 chose against, and the one the doc warns of for `ClaimNode`, put back one at a time, breaks `NoLeaseDeadlock`, for the reason the row says.

The doc's admission is true, with one exception it does not make. Two patches that name the same nodes in opposite orders deadlock each other, with or without a lease: that is `opposite-order` and `opposite-order-leased`. Two `psql` sessions that run the statement of `LockNode` on two rows in opposite orders end with `deadlock detected` on PostgreSQL 16, so the counterexample is not an artifact of the model. That replay does not go through `Apply`. A patch that changes an edge or a parent takes the organization's graph lock before it locks any node, so two such patches take turns and cannot deadlock. `graph-patches` holds. The deadlock needs a patch that changes no edge and no parent, such as `complete_node`, `hold_node`, `drop_node` or an `update_node` that leaves the parent alone, and the other patch can be one that does.

`sorted-writes` is the fix the doc names, and it is enough. Locking a patch's write set in a fixed order before it writes removes every deadlock the model can reach, with the reaper and both claims as they are. It needs the write set before the first write, which the model assumes. A cascade already counts its nodes first in `dropTargets`, but aliases and parents are resolved while a patch runs. A fix would lock the set with `FOR NO KEY UPDATE`, the mode #201 moved the fence to, in id order.

`SKIP LOCKED` in the reaper is needed for `NoDeadlock` as well as for the lease rule. `reaper-waits` deadlocks with patches that lock their nodes in order, since the reaper takes its nodes in expiry order and not in node order.
