# Watch

A TLA+ model of the change stream's cursor: every order in which up to three concurrent transactions can write events and commit, while one consumer reads pages from a position, stops at any point, and resumes from any cursor it was handed. An event id is minted before commit, so a cursor that was just the last id would skip an event for good. The specs pin the page arithmetic; this checks that no order of commits, page sizes, partial reads and restarts loses an event inside its bounds.

Run it with `formal/check.sh watch`, or `formal/check.sh --drift watch` for the digest alone. [The guide to the formal models](../README.md) has the layout, and what to do when the covered code changes.

Last in sync: the change that added this model (#232), files `d822f0e216ecbce2b910920453d076f17c1aa625`

## What it checks

| Rule | In plain words | If it breaks | Today |
|---|---|---|---|
| `NoSkippedEvent` | Every event that is committed, or may still commit, is already sent or is returned by the next read from the position the stream holds | An event is lost for good | Holds |
| `ResumeLosesNothing` | The same holds from the last cursor the consumer kept, whichever cursor it was handed, whatever page size it resumes with | A consumer that restarts misses an event | Holds |
| `NoRedelivery` | A read from a cursor never returns an event the cursor already accounts for | An event comes back on every read | Holds |
| `SeenAboveBoundary` | A cursor lists no sent event below its boundary | `decodeCursor` refuses the cursor, so the consumer cannot resume from it | Holds |
| `BoundaryNeverRetreats` | A read never takes the boundary below the one it started from | Everything below the boundary is read again | Holds |
| `SeenOnlyInFlight` | The comment on `position` taken literally: the seen set is the events of transactions that were in flight when the position was taken | A cursor grows without bound while one old transaction is open | Does not hold, see [What it found](#what-it-found) |

`code` in `checks` is the code as it stands, and the first five rules are the ones it must keep. Every other row changes one thing and expects a rule to break. Two rows change nothing. `seen-comment` runs the code with `SeenOnlyInFlight` and expects it to break. `late-low-id` runs the code with `NoLateLowId`, which says no event is ever sent after one with a higher id, and expects that to break: it shows the model reaches the case the cursor exists for, and the code gets through it.

| Row | What it changes | Breaks | What TLC shows |
|---|---|---|---|
| `naive-ulid-cursor` | The cursor is the last event id, and the query is `id > cursor` | `NoSkippedEvent` | One transaction mints id 1 and stalls, another mints id 2 and commits, and the cursor becomes 2. Id 1 is below it when it commits |
| `last-tx-cursor` | After the first read, the cursor is the last row's `tx_id`, not a boundary taken from a snapshot: the naive cursor in transaction ids | `NoSkippedEvent` | Transaction 1 is open, and transaction 2 commits and is read, so the cursor becomes 2. Transaction 1 is below it when it commits |
| `xmax-boundary` | The boundary is `pg_snapshot_xmax`, not `pg_snapshot_xmin` | `NoSkippedEvent` | Transaction 1 is open and transaction 2 aborts. The xmax is 3, so the boundary passes transaction 1 |
| `boundary-after-rows` | `read` takes the boundary after the page, not before | `NoSkippedEvent` | A transaction commits between the page and the boundary. Its rows missed the page, and its id is below the boundary |
| `past-full-page` | After a full page the boundary moves to the read's | `NoSkippedEvent` | A transaction wrote two events and the page holds one. The other is below the new boundary and unread |
| `ignore-partial` | After part of a page shorter than the page size, the boundary moves to the read's | `ResumeLosesNothing` | The cursor handed with the first of two events has a boundary above the second. The stream itself is fine, so only a resume loses it |
| `drop-seen` | The cursor lists no sent events | `NoRedelivery` | An event at or above the boundary is sent again by the next read |
| `no-prune` | `after` keeps seen events that fall below the new boundary | `SeenAboveBoundary` | The cursor holds an event below its boundary, which `decodeCursor` refuses |
| `no-boundary-filter` | `ListEventsFromPosition` leaves out `tx_id >= min_tx_id` | `BoundaryNeverRetreats` | Every event below the boundary is read again, and the boundary slides back to the oldest of them |
| `seen-comment` | Nothing | `SeenOnlyInFlight` | See [What it found](#what-it-found) |
| `late-low-id` | Nothing | `NoLateLowId` | One transaction mints id 1 and stalls, another mints id 2 and commits, and the stream sends id 2. Then id 1 commits and the stream sends it |

Each variant row's bounds sit inside `code`'s, so each counterexample is a path through the states `code` explores, where the code does the right thing instead.

## What it covers

| Action in `Watch.tla` | Code |
|---|---|
| `TakesXid`, `Mints`, `Inserts`, `Commits`, `Aborts` | A transaction that records events: `recorder.event` in `domain/events.go` mints the id with `newULID` and calls `CreateEvent` in `queries/events.sql`. Project creation in `domain/project.go` calls `CreateEvent` the same way. `tx_id` defaults to `pg_current_xact_id()` at the insert, in migration 00016, and the row is visible from the commit |
| `OpenBoundary`, `OpenRows` | `origin` in `domain/watch.go`, with `SnapshotXMin` and `ListEventPositionsFrom` in `queries/events.sql`. Two statements in one `WithTx` transaction |
| `ReadBoundary`, `ReadPage` | `read` in `domain/watch.go`, with `SnapshotXMin` and `ListEventsFromPosition`. Two statements again. `BoundaryTakenLate` is only for `boundary-after-rows` |
| `Delivers` | The `send` of each event in `catchUp`, with the cursor `encodeCursor(w.after(b, i+1))` |
| `PageDone` | `w.pos = next` where `next` is `w.after(b, len(b.events))`. The model hands out a cursor on every page, even an empty one. The code does so on an empty page only when `refresh` holds, see [Left out](#left-out) |
| `Resumes` | `decodeCursor` and `resume = &p` in `WatchEvents` |
| `Matches`, `Before`, `FirstN` | The `WHERE`, `ORDER BY tx_id, id` and `LIMIT` of `ListEventsFromPosition` |
| `AfterPos` | `after` in `domain/watch.go` |
| `OriginPos` | `origin` in `domain/watch.go` |
| `Decodes` | The check in `decodeCursor` that no seen event is below `XMin` |
| `Xmin`, `Xmax` | `pg_snapshot_xmin` and `pg_snapshot_xmax` of `pg_current_snapshot()` |
| `Hand` | A cursor sent to the consumer, which keeps it or not |

`AfterPos` was also run against `after` itself: 4,000 random positions, pages and counts went through TLC's `AfterPos` and through `watcher.after`, and the two agreed on every boundary and seen set. The same vectors disagree with `ignore-partial` (94 of 4,000), `past-full-page` (83) and `no-prune` (1,325). That run was a one-off and is not kept here.

## Bounds

For `code`: three transactions, each writing up to two events, four event ids in all. A stream opens once with a page size of 1, 2 or 3, and picks again each time it resumes. The consumer keeps or drops each cursor it is handed, so the one it resumes from can be any of them. That is 2,214,531 distinct states, under a minute on four cores. The variants use two transactions, three event ids and page sizes 1 and 2 (`ignore-partial` uses 3). A pass says nothing beyond them. A one-off run with five event ids passed too, over 6,215,931 states.

**Simplified:**

- The model has one stream over every event. Policy and the project and operation filters only narrow what the query returns or whether a consumed row is sent, and the arithmetic of the position is the same.
- A transaction takes its id at its first write, which the model lets come before or at its first event. Minting an id is a step of its own, so ids are in neither transaction id order nor commit order. Within one transaction the ids follow the order of the inserts.
- `WithTx` opens a transaction at the server's default isolation level, READ COMMITTED, so the boundary and the rows are read under two snapshots. Under REPEATABLE READ they would share one, which is one of the orders the model already allows.
- A stream from now treats every event committed before its rows were read as already held. That is what "from now" means.
- A minted id counts as an event that may commit, with the transaction id its writer holds or will hold, which is at least the next one.

**Left out:**

- The wake signal in `wake.go`. A read can happen at any time in the model, so what the signal does or fails to do changes only how soon.
- Progress. The model says no event is lost, not that a stalled transaction does not hold the stream back. By design it does.
- The replay window and the partitions. A cursor older than the window is refused, and the model lets a consumer resume from any.
- Several consumers, which share nothing, and subtransactions, prepared transactions and the 32-bit wraparound of transaction ids, which `xid8` avoids.
- The cursor's encoding and its `At` field.
- **A restore onto another PostgreSQL cluster.** `tx_id` and a cursor's boundary are transaction ids of one cluster, and the model has one transaction counter. `skift admin restore` keeps `tx_id` as it was, so on a server whose counter is lower, new events sit below a cursor kept from the old one and are never sent. A review reproduced this against PostgreSQL 16. It is a gap in the code, not a rule this model checks.
- **The quiet-stream refresh.** `refresh` in `catchUp` compares the read time with `w.pos.At`, which `after` sets to the read time on every read, so the two are never an hour apart and the branch cannot fire. The model hands out a cursor on every page, which allows more than the code does, so its result holds.

## What it found

The cursor holds. Inside the bounds no order of commits, aborts, page sizes, partial reads and restarts makes a position or a kept cursor lose an event or account for one wrongly. Each variant that does is a way the code could have been written and is not.

**The comment on `position` says more than the code does.** It reads that the seen set "stays small: it is the events of transactions that were in flight when the position was taken". `seen-comment` finds a counterexample at once. Transaction 1 is open and transaction 2 commits an event. The position lists that event, and transaction 2 was not in flight. The boundary cannot pass transaction 1, so the seen set holds every event delivered since, from every transaction at or above the oldest one in flight, finished or not. It grows by one per event until that transaction ends. Against PostgreSQL 16 with a transaction left open and 20 patches committed behind it, the cursor held a boundary and 20 seen events, and after the transaction committed and the stream caught up it held none. The boundary is the xmin of a snapshot, which PostgreSQL takes over the whole server: a transaction with an id in another database pinned it too. A busy server with a long write transaction anywhere on it turns every cursor into a growing list.

**One clause of `after` has no spec.** `n < len(b.events)` is what keeps the cursor handed with an early event of a short page from naming a boundary above the rest. Take it out and all five specs in `watch_position_test.go` and all nine `Change stream` specs still pass. The unit spec that looks like it covers it has a page of three events and a page size of three, so the full-page clause is what holds the boundary there. `ignore-partial` is that mutation. A spec that reads two events in one page of three, keeps only the first event's cursor, and resumes from it passes on the code and fails without the clause, with the second event never delivered.

**The doc and the code disagree in three places.** The `id` row of the Event table in `docs/domain-model.md` says a ULID "doubles as the stream cursor", and the Change stream section and the code say it must not. The Change stream section says the commit-ordered cursor is "deferred with the stream itself", and `WatchEvents` is built. It says the boundary is one "below which every transaction is known to have committed", and the code's boundary is below which every transaction has finished, committed or not.

**A naive cursor is still in the queries.** `ListEventsAfter` in `queries/events.sql` is commented as "the stream" and is `id > $after`, the cursor the model's `naive-ulid-cursor` row breaks. Only a spec calls it. The guard flags any new Go that does.
