---
name: lease-fencing
description: Use when changing how skift claims, renews, releases, expires or fences a lease, including the order of LockNode and the lease read, the readiness recheck, the WHERE clauses in queries/leases.sql, or anything that compares expires_at with a clock. Model-checks every interleaving of claims, holder writes, the reaper and crashes on one node with TLA+.
---

# Lease fencing

Specs check the crossings someone thought of. This checks every order in which up to three concurrent transactions can touch one node and its leases, in a small model of the locking, with time passing and crashes at any step.

## Run it

```bash
.claude/skills/lease-fencing/check.sh
```

It takes under a minute on a laptop, needs `mise`, and downloads a pinned TLC and Java on its first run. Neither is added to `mise.toml`. No database is needed.

```bash
.claude/skills/lease-fencing/check.sh --drift
```

`--drift` does only the digest comparison, described under "What it covers", and exits. It needs no Java and no TLC, so it takes a moment. `make lint` runs it as hk's `lease-fencing` step on any covered file, and CI's `model` job runs the full script.

## What it checks

| Rule | In plain words | If it breaks | Today |
|---|---|---|---|
| `OneLeasePerNode` | A node never has two unreleased leases, even without the `leases_live_idx` index behind it | Two agents do the same work | Holds |
| `NoWriteAfterReclaim` | Once a node is claimed again, no write lands under the earlier lease | A late result overwrites the new holder's work | Holds |
| `ExpiryIsFinal` | Once a write without a lease has gone ahead because the lease had expired, no write lands under that lease | A dead attempt comes back, or overwrites the other write | Holds |

Every line of the script should read `ok`. `code` is the code as it stands. Every other line changes one thing and expects a rule to break, which shows that the rules can fail.

## What it found

PostgreSQL's `now()` is the time the transaction began, not the time the statement runs. A holder's write that begins before its lease expires, then waits or runs slowly, still judges the lease live afterwards. A write without a lease used to step over the expired lease and leave it unreleased, so the holder's late heartbeat could renew it: the node was done with a live lease on it, and `reopen_node` was refused. A late patch overwrote the other write.

A write without the lease now releases it as expired, and a released lease is never live again. `keep-expired` is the old behavior, and `internal/domain/expired_lease_test.go` replays it against PostgreSQL.

`clock-timestamp` is the fix that looks simpler and is worse. Replacing `now()` with `clock_timestamp()` in the lease queries lets a lease expire between a claim's `ExpireLeasesForNode` and its `IsReady`, so the claim goes on to create a second unreleased lease. Only the index stops it.

## What it covers

Last in sync: the commit that stopped an expired lease counting toward `human_touched`, files `93f666867fd3ca79df690cc6a336396431ef5760`

The second value is a digest of the files that the `covered` file beside `check.sh` lists, one path per line. `check.sh` and `hk.pkl` both read it. The script compares it, because a squash merge discards a branch's commits.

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

**Bounds:** one node, three leases, a clock of five ticks, a lease lasting two ticks, and three concurrent transactions for `code` (two for the variants that must break). A pass says nothing beyond them.

**Simplified:** `ClaimNext` is treated as a `Claim` that may give up at any time, which allows everything `SKIP LOCKED` does. The fence admits a holder write whenever no other lease is live, which is the patch's rule and looser than the heartbeat's.

**Left out:** deadlocks, replays of a request id, node status, holds, blockers and other readiness conditions, policy, several nodes in one patch, and a difference between the clocks of the service (which computes `expires_at`) and PostgreSQL (which judges it).

## When you change the code

1. Run the script. `DRIFT` means that a covered file has changed since the last sync. The model does not read the Go or SQL, so until you do the next steps its `ok` lines describe the old code.
2. Read the diff against the table above. If no row's behavior changed, go to step 5.
3. Change the matching action in `Leases.tla` to do what the code now does, even if you suspect it is wrong. If you removed or reordered a guard, see whether a `Variant` already describes it.
4. Run the script again. If `code` fails, read the steps TLC prints, then replay them against PostgreSQL as a spec, using `pauser` and `tracedStore` as `internal/domain/lock_order_test.go` does. If the replay reproduces it, it is a bug: fix the code and keep the spec. If not, the model is wrong: fix the action. Never weaken a rule to get a pass.
5. Once the model describes the code, put the digest that `DRIFT` printed in `Last in sync` above, with the commit it was confirmed at. Never update it only to silence the script.

To see a result as a chart, use the pstack `/statechart` skill with a config that `KEEP_DIR` leaves behind. Set `KEEP_DIR` to a folder outside the repository.
