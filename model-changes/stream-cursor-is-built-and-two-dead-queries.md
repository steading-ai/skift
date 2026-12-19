# The change stream is built, and two unused queries go

## docs/domain-model.md

```
Time-ordered, so it doubles as the stream cursor
```

This is the `id` row of the Event table. It said the ULID is the stream cursor. The Change stream section says the opposite: a ULID is minted before commit, so a transaction can take a low id and commit after a higher one was delivered, and a cursor that was the last id would skip it. The code agrees with the section (`internal/domain/watch.go`), and `formal/watch` shows each id-based cursor losing an event. The row now says the id is time-ordered but not the cursor, and points at the section. No ADR decides this. The Change stream section does.

```
The cursor therefore has to carry a commit-ordered position, which in PostgreSQL means a snapshot-aware boundary below which every transaction is known to have committed.
```

The boundary is the xmin of a snapshot, below which every transaction has finished, committed or not. A transaction that aborted is below it too, and `formal/watch` counts it as finished. The sentence now says "finished". The rule the line carried is unchanged: the cursor is a commit-ordered boundary, not an id.

```
This is deferred with the stream itself, and it is written down here so the naive version does not get built.
```

The stream is built: `WatchEvents` exists and carries the position this section describes. The sentence now says so and points at the model that checks the naive cursors. No ADR decides this.

## internal/store/queries/events.sql

```
-- The stream: everything in an organization after a cursor, oldest first.
-- name: ListEventsAfter :many
SELECT * FROM events
WHERE org_id = $1 AND id > sqlc.arg(after_id)
ORDER BY id
LIMIT sqlc.arg(page_size);
```

`ListEventsAfter` read events after an id. That is the cursor the Change stream section says must not be built, and `naive-ulid-cursor` in `formal/watch` is the counterexample. The stream reads through `ListEventsFromPosition`. Only a spec called it, and that spec and the store's tenant-scoping spec now use `ListEventsFromPosition`, which has the same org predicate. No ADR decides this.

## internal/store/queries/nodes.sql

```
-- name: GetNodesForUpdate :many
SELECT * FROM nodes
WHERE org_id = $1 AND id = ANY(sqlc.arg(ids)::text[])
ORDER BY id
FOR UPDATE;
```

`GetNodesForUpdate` locked a set of nodes in id order, with `FOR UPDATE`. Nothing calls it, and `FOR UPDATE` is the mode the fence moved off in #201, so a later caller would take a stronger lock than the Lock order section describes. It goes. A patch's write-set lock, if one is built, writes its own query in `FOR NO KEY UPDATE`; `formal/locks` row `sorted-writes` checks that order. No ADR decides this.
