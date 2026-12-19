---
name: lease-fencing
description: Use when changing how skift claims, renews, releases, expires or fences a lease, including the order of LockNode and the lease read, the readiness recheck, the WHERE clauses in queries/leases.sql, or anything that compares expires_at with a clock. Model-checks every interleaving of claims, holder writes, the reaper and crashes on one node, and the order of node, lease and graph locks across two nodes, with TLA+.
---

# Lease fencing

The lease model lives in [formal/leases](../../../formal/leases/README.md). It checks every order in which up to three concurrent transactions can claim, write, expire and crash around one node.

```bash
formal/check.sh leases   # one node: claims, renewals, expiry, fencing
formal/check.sh locks    # two nodes: lock order and deadlocks
```

It takes under a minute and needs only `mise`. Every line should read `ok`.

When you change lease code:

1. Run it. `DRIFT` means the code the model covers has changed since it was last confirmed.
2. Follow "When the covered code changes" in [formal/README.md](../../../formal/README.md): bring the model in line with the code, run it again, and replay any failure against PostgreSQL before you call it a bug or a modelling mistake.
3. Only then record the new digest in the `Last in sync` line of `formal/leases/README.md`.

What each model stands for, its bounds, and the bug it found are in [formal/leases/README.md](../../../formal/leases/README.md) and [formal/locks/README.md](../../../formal/locks/README.md).
