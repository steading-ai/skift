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
| `ExpiredLeaseReleased` | None yet. Only the `release-expired` variant takes it |
| `SqlNow` | `now()` in a transaction opened by `WithTx` in `store/store.go` |

Each action is one SQL statement, or Go between statements that touches no shared state. A write becomes visible at `Commits`.

## Bounds

One node, three leases, a clock that runs from 0 to 4 (four ticks), a lease lasting two ticks, and three concurrent transactions for `code` (two for the variants that must break). A pass says nothing beyond them.

**Simplified:** `ClaimNext` is treated as a `Claim` that may give up at any time, which allows everything `SKIP LOCKED` does. The fence admits a holder write whenever no other lease is live, which is the patch's rule and looser than the heartbeat's.

**Left out:** deadlocks, replays of a request id, node status, holds, blockers and other readiness conditions, policy, several nodes in one patch, and a difference between the clocks of the service (which computes `expires_at`) and PostgreSQL (which judges it).

## Known finding

PostgreSQL's `now()` is the time the transaction began, not the time the statement runs. A holder's write that begins before its lease expires, then waits or runs slowly, still judges the lease live afterwards.

1. A worker's heartbeat begins just before its lease expires.
2. The lease expires.
3. A person completes the node. No lease is needed, because it has expired.
4. The heartbeat takes the node lock, judges the lease by the time it began, and renews it.

The node is now done and carries a live lease, and the person's `reopen_node` is refused with `ErrLeaseRequired` until the lease ends. With a patch in place of the heartbeat, the worker's edit overwrites the person's. Both were replayed against PostgreSQL at `5f9f272`. Another agent's claim is not affected, because a claim releases the expired lease, and a released lease is never live.

Two fixes were modelled, and neither is in the code:

- **`release-expired` holds:** a write without a lease that finds an expired one releases it as expired, as a claim already does, and is refused if the lease was renewed in the meantime. A released lease is never live again, whatever time a transaction began. The release has to be written after every node lock the patch takes, to keep to the Lock order section of `docs/domain-model.md`. This model does not check for deadlocks.
- **`clock-timestamp` is worse than the bug:** replacing `now()` with `clock_timestamp()` in the lease queries lets a lease expire between a claim's `ExpireLeasesForNode` and its `IsReady`, so the claim goes on to create a second unreleased lease. Only the index stops it.
