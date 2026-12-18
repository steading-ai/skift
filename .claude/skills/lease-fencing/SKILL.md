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

It takes under a minute on a laptop. It needs `mise`, which installs the Java and TLC pinned in `mise.toml` if they are missing. No database is needed. `KEEP_DIR=<dir>` keeps TLC's output there.

```bash
.claude/skills/lease-fencing/check.sh --drift
```

`--drift` only checks that the covered code still matches the model, described under "When you change the code", and needs neither Java nor TLC. `make lint` runs it as hk's `lease-fencing` step on any covered file, and CI's `model` job runs the full script.

## What it checks

| Rule | In plain words | If it breaks | Today |
|---|---|---|---|
| `OneLeasePerNode` | A node never has two unreleased leases, even without the `leases_live_idx` index behind it | Two agents do the same work | Holds |
| `NoWriteAfterReclaim` | Once a node is claimed again, no write lands under the earlier lease | A late result overwrites the new holder's work | Holds |
| `ExpiryIsFinal` | Once a write without a lease has gone ahead because the lease had expired, no write lands under that lease | See the known finding | **Broken** |

Every result line should read `ok`. `code` is the code as it stands. `known-finding` expects `ExpiryIsFinal` to break. The `no-*` lines each remove one guard and expect a rule to break, which shows that the rules can fail. `clock-timestamp` and `release-expired` are candidate fixes.

## Known finding

PostgreSQL's `now()` is the time the transaction began, so a heartbeat or patch that begins just before its lease expires can still renew it, or write under it, after a person has completed the node without the lease. The steps, the replay against PostgreSQL and the two modelled fixes are in [reference.md](reference.md#known-finding). When this is fixed, make the fix the model's `code` variant, check `ExpiryIsFinal` on the `code` line, and keep today's behavior as a variant that must break it.

## When you change the code

Last in sync: commit `5f9f272`, files `ef4010612ec08363759a183bd2a0d8d1eef867f7`

The second value is a digest of the files that `covered`, beside `check.sh`, lists one path per line. `check.sh` and `hk.pkl` both read that list. The script compares a digest rather than a commit, because a squash merge discards a branch's commits.

1. Run the script. `DRIFT` means that a covered file has changed, moved or gone since the last sync. The model does not read the Go or SQL, so until you do the next steps its `ok` lines describe the old code.
2. Read the diff against the table of actions in [reference.md](reference.md#what-it-covers). If no row's behavior changed, go to step 5. If code moved to another file, update `covered`.
3. Change the matching action in `Leases.tla` to do what the code now does, even if you suspect it is wrong. If you removed or reordered a guard, see whether a `Variant` already describes it.
4. Run the script again. If `code` fails, read the steps TLC prints, then replay them against PostgreSQL as a spec, using `pauser` and `tracedStore` as `internal/domain/lock_order_test.go` does. If the replay reproduces it, it is a bug: fix the code and keep the spec. If not, the model is wrong: fix the action. Never weaken a rule to get a pass.
5. Once the model describes the code, put the digest that `DRIFT` printed in `Last in sync` above, with the commit it was confirmed at. Never update it only to silence the script.

What a pass covers, and what it leaves out, is in [reference.md](reference.md#bounds). To see a result as a chart, use the pstack `/statechart` skill with a config that `KEEP_DIR` leaves behind.
