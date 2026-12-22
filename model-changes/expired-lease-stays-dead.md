# An expired lease stays dead once someone writes past it

## docs/domain-model.md

```
Its lease is written last: the release a `complete_node` asked for, or else the renewal.
```

This is the Patch row of the Lock order table. It said that a patch writes one lease, its own. A patch now also releases an expired lease on a node it writes, so that a heartbeat or patch that began before the expiry cannot revive it. The row now says "Leases are written last" and lists both. The rule the line carried is unchanged: a patch writes no lease until it holds every node lock it will take. No ADR decides this. The Lock order and Fencing sections of `docs/domain-model.md` do.

## internal/store/queries/events.sql

```
WHERE org_id = $1 AND node_id = $2 AND principal_kind = 'user'
```

This is the condition behind `human_touched`, and it counted every event on the node by a user principal. That was the same as "a user wrote to this node" until a patch could release someone else's expired lease. Filing a child under a node now writes an `expire_lease` event on that node under the filer's name, though the filer changed nothing on it. The query leaves that operation out, which keeps the meaning in [ADR-006](../docs/adrs/006-provenance-not-authority.md): whether a human has ever touched a node.
