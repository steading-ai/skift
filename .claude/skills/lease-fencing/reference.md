# Lease fencing: reference

What the model in `Leases.tla` stands for. [SKILL.md](SKILL.md) says how to run it and what to do when the code changes.

## What it covers

| Action in `Leases.tla` | Code |
|---|---|
| `NodeLocked` | `LockNode` in `queries/nodes.sql`, `LockNextReady` in `store/ready.go`, the `SKIP LOCKED` in `ListExpiredLeases` |
| `StaleLeaseExpired` | `expireOn` and `ExpireLeases` in `domain/lease.go` |
| `ReadinessRechecked` | `isReady`, called from `leaseLocked` in `domain/lease.go` |
| `FenceChecked` | `fence` in `domain/patch.go`, the second `heldLease` in `leaseOp` |
| `LeaseWritten` | `RenewLease`, `ReleaseLiveLease` and `ExtendLease` in `queries/leases.sql`, `settleLease` in `domain/patch.go` |
| `ClaimBegins`, then `Commits` | `Claim` and `ClaimNode`, through `leaseLocked` |
| `HolderWriteBegins` | `Heartbeat`, `Release`, and a patch on the leased node |
| `PatchElsewhereBegins` | A patch that carries the lease and writes only other nodes, so never locks the leased node |
| `WriteWithoutLeaseBegins` | A patch with no lease id, such as a person's edit |
| `ExpiredLeaseReleased` | `noteLapsed` and `expireLapsed` in `domain/patch.go` |
| `SqlNow` | `now()` in a transaction opened by `WithTx` in `store/store.go` |

Each action is one SQL statement, or Go between statements that touches no shared state. A write becomes visible at `Commits`.

## Bounds

One node, three leases, a clock that runs from 0 to 4 (four ticks), a lease lasting two ticks, and three concurrent transactions for `code` (two for the variants that must break). A pass says nothing beyond them.

**Simplified:** `ClaimNext` is treated as a `Claim` that may give up at any time, which allows everything `SKIP LOCKED` does. The fence admits a holder write whenever no other lease is live, which is the patch's rule and looser than the heartbeat's.

**Left out:** deadlocks, replays of a request id, node status, holds, blockers and other readiness conditions, policy, several nodes in one patch, and a difference between the clocks of the service (which computes `expires_at`) and PostgreSQL (which judges it).

## What it found

PostgreSQL's `now()` is the time the transaction began, not the time the statement runs. A holder's write that begins before its lease expires, then waits or runs slowly, still judges the lease live afterwards. A write without a lease used to step over the expired lease and leave it unreleased, so the holder's late heartbeat could renew it: the node was done with a live lease on it, and `reopen_node` was refused. A late patch overwrote the other write.

A write without the lease now releases it as expired, and a released lease is never live again. `keep-expired` is the old behavior, and `internal/domain/expired_lease_test.go` replays it against PostgreSQL.

`clock-timestamp` is the fix that looks simpler and is worse. Replacing `now()` with `clock_timestamp()` in the lease queries lets a lease expire between a claim's `ExpireLeasesForNode` and its `IsReady`, so the claim goes on to create a second unreleased lease. Only the index stops it.
