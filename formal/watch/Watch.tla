-------------------------------- MODULE Watch --------------------------------
(* The change stream's cursor: writer transactions that mint an event id    *)
(* and commit in any order, and one consumer that reads pages, stops, and   *)
(* resumes from a cursor it was handed. README.md maps each action to the   *)
(* Go and SQL it describes.                                                 *)
(*                                                                          *)
(* Variant is "code" for the code. Each other value changes one thing:      *)
(*   naive-ulid-cursor    the cursor is the last event id                   *)
(*   last-tx-cursor       the cursor is the last row's transaction id       *)
(*   xmax-boundary        the boundary is the snapshot's xmax, not its xmin *)
(*   boundary-after-rows  the boundary is read after the rows, not before   *)
(*   past-full-page       a full page advances the boundary past what it    *)
(*                        did not reach                                     *)
(*   ignore-partial       a page only part consumed advances the boundary   *)
(*   drop-seen            the cursor lists no delivered events              *)
(*   no-prune             the cursor keeps delivered events below the       *)
(*                        boundary                                          *)
(*   no-boundary-filter   the query leaves out tx_id >= the boundary        *)
(*   seen-comment         the code, with the ghost SeenOnlyInFlight needs   *)
(*   late-low-id          the code, with the ghost NoLateLowId needs        *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Writers,    \* concurrent transactions that write events; each runs once
    MaxRows,    \* most events one transaction writes
    MaxEvents,  \* most event ids minted in all
    PageSizes,  \* page sizes a stream may be opened with
    Variant     \* "code" is the code; each other value changes one thing

VARIABLES
    nextXid,  \* the next transaction id PostgreSQL will assign
    nextId,   \* the next event id: ULIDs sort by when they were minted
    wr,       \* each writer: its state, transaction id, minted id, rows written
    rows,     \* every event row inserted, committed or not, as [id, tx]
    pc,       \* where the stream is: closed, obound, idle, rbound, late, page
    psz,      \* the page size of the open stream
    snap,     \* the boundary the stream's current read took
    page,     \* the rows the current read returned, in stream order
    k,        \* how many rows of page the consumer has been sent
    pos,      \* the position the stream holds in memory
    got,      \* the rows the consumer holds, which a position may rely on
    stored,   \* the last cursor the consumer kept: where it resumes
    flight,   \* ghost: the transactions in flight when snap was taken
    retreated, \* ghost: a position moved to a lower boundary than the last
    outside,  \* ghost: a position listed an event of a transaction not in flight
    late      \* ghost: an event was sent after one with a higher id

vars == <<nextXid, nextId, wr, rows, pc, psz, snap, page, k, pos, got, stored,
          flight, retreated, outside, late>>
db == <<nextXid, nextId, wr, rows>>
reader == <<pc, psz, snap, page, k, pos, got, stored, flight, retreated, outside, late>>
ghosts == <<flight, retreated, outside, late>>

ASSUME /\ MaxRows \in Nat /\ MaxEvents \in Nat
       /\ PageSizes \subseteq Nat \ {0} /\ PageSizes /= {}

Symmetry == Permutations(Writers)

Min(a, b) == IF a < b THEN a ELSE b
SetMin(S) == CHOOSE m \in S : \A n \in S : m <= n
SetMax(S) == CHOOSE m \in S : \A n \in S : n <= m

Fresh == [st |-> "open", xid |-> 0, mint |-> 0, n |-> 0]
NoCursor == [has |-> FALSE, pos |-> [x |-> 0, seen |-> {}], got |-> {}]

Init ==
    /\ nextXid = 1
    /\ nextId = 1
    /\ wr = [w \in Writers |-> Fresh]
    /\ rows = {}
    /\ pc = "closed"
    /\ psz = 0
    /\ snap = 0
    /\ page = <<>>
    /\ k = 0
    /\ pos = [x |-> 0, seen |-> {}]
    /\ got = {}
    /\ stored = NoCursor
    /\ flight = {}
    /\ retreated = FALSE
    /\ outside = FALSE
    /\ late = FALSE

-----------------------------------------------------------------------------
(* The database. *)

Active(w) == wr[w].st = "open"
Running == {wr[w].xid : w \in {v \in Writers : Active(v) /\ wr[v].xid > 0}}
CommittedTx == {wr[w].xid : w \in {v \in Writers : wr[v].st = "committed"}}
AbortedTx == {wr[w].xid : w \in {v \in Writers : wr[v].st = "aborted"}}

(* pg_snapshot_xmin: the lowest transaction id still in progress, or one past
   the highest that has completed when none is. pg_snapshot_xmax is always one
   past the highest that has completed, so a transaction in flight can sit
   below it. *)
Xmin == IF Running = {} THEN 1 + SetMax(CommittedTx \cup AbortedTx \cup {0})
        ELSE SetMin(Running)
Xmax == 1 + SetMax(CommittedTx \cup AbortedTx \cup {0})
(* The field of pg_current_snapshot() the boundary is taken from. *)
Boundary == IF Variant = "xmax-boundary" THEN Xmax ELSE Xmin

(* What a statement now can see: the rows of committed transactions. *)
Visible == {r \in rows : r.tx \in CommittedTx}

(* Every event that is, or may yet become, committed: inserted rows of
   transactions that have not aborted, and ids minted but not inserted. A
   transaction that has no id yet gets one at or above nextXid. *)
Pending ==
    {[id |-> wr[w].mint, tx |-> IF wr[w].xid > 0 THEN wr[w].xid ELSE nextXid] :
        w \in {v \in Writers : Active(v) /\ wr[v].mint > 0}}
Live == {r \in rows : r.tx \notin AbortedTx} \cup Pending

(* A transaction that writes events takes a transaction id at its first write,
   which may be before it writes an event; mints each event's id, which is
   not in transaction id order; inserts the row; and commits or aborts. A row
   is visible from the commit. *)
TakesXid(w) ==
    /\ Active(w) /\ wr[w].xid = 0
    /\ wr' = [wr EXCEPT ![w].xid = nextXid]
    /\ nextXid' = nextXid + 1
    /\ UNCHANGED <<nextId, rows, reader>>

Mints(w) ==
    /\ Active(w) /\ wr[w].mint = 0 /\ wr[w].n < MaxRows /\ nextId <= MaxEvents
    /\ wr' = [wr EXCEPT ![w].mint = nextId]
    /\ nextId' = nextId + 1
    /\ UNCHANGED <<nextXid, rows, reader>>

Inserts(w) ==
    /\ Active(w) /\ wr[w].mint > 0
    /\ LET x == IF wr[w].xid = 0 THEN nextXid ELSE wr[w].xid IN
       /\ rows' = rows \cup {[id |-> wr[w].mint, tx |-> x]}
       /\ wr' = [wr EXCEPT ![w].xid = x, ![w].mint = 0, ![w].n = @ + 1]
       /\ nextXid' = IF wr[w].xid = 0 THEN nextXid + 1 ELSE nextXid
    /\ UNCHANGED <<nextId, reader>>

Commits(w) ==
    /\ Active(w) /\ wr[w].mint = 0 /\ wr[w].n >= 1
    /\ wr' = [wr EXCEPT ![w].st = "committed"]
    /\ UNCHANGED <<nextXid, nextId, rows, reader>>

Aborts(w) ==
    /\ Active(w) /\ (wr[w].xid > 0 \/ wr[w].mint > 0)
    /\ wr' = [wr EXCEPT ![w].st = "aborted"]
    /\ UNCHANGED <<nextXid, nextId, rows, reader>>

-----------------------------------------------------------------------------
(* The query and the position arithmetic. A position is [x, seen]: x is the
   boundary, seen the delivered rows at or above it. *)

SeenIds(p) == {s.id : s \in p.seen}

(* The WHERE clause of ListEventsFromPosition. *)
Matches(p, r) ==
    CASE Variant = "naive-ulid-cursor" -> r.id > p.x
      [] Variant = "no-boundary-filter" -> r.id \notin SeenIds(p)
      [] OTHER -> r.tx >= p.x /\ r.id \notin SeenIds(p)

(* ORDER BY tx_id, id *)
Before(a, b) ==
    IF Variant = "naive-ulid-cursor"
    THEN a.id < b.id
    ELSE a.tx < b.tx \/ (a.tx = b.tx /\ a.id < b.id)

RECURSIVE Sorted(_)
Sorted(S) ==
    IF S = {} THEN <<>>
    ELSE LET m == CHOOSE r \in S : \A q \in S : r = q \/ Before(r, q)
         IN <<m>> \o Sorted(S \ {m})

(* LIMIT page_size *)
FirstN(s, n) == SubSeq(s, 1, Min(n, Len(s)))

(* origin: the boundary of the snapshot, with every row visible at or above it
   counted as seen. *)
OriginPos ==
    CASE Variant = "naive-ulid-cursor"
            -> [x |-> SetMax({r.id : r \in Visible} \cup {0}), seen |-> {}]
      [] Variant = "drop-seen" -> [x |-> snap, seen |-> {}]
      [] OTHER -> [x |-> snap, seen |-> {r \in Visible : r.tx >= snap}]

(* after: the position once the first n rows of the page are consumed. *)
AfterPos(n) ==
    LET len == Len(page)
        stops == CASE Variant = "past-full-page" -> n > 0 /\ n < len
                   [] Variant = "ignore-partial" -> n > 0 /\ len = psz
                   [] OTHER -> n > 0 /\ (n < len \/ len = psz)
        x == IF Variant = "naive-ulid-cursor" THEN (IF n > 0 THEN page[n].id ELSE pos.x)
             ELSE IF Variant = "last-tx-cursor" THEN (IF n > 0 THEN page[n].tx ELSE pos.x)
             ELSE IF stops THEN Min(snap, page[n].tx)
             ELSE snap
        consumed == {page[i] : i \in 1..n}
        kept == IF Variant = "no-prune" THEN pos.seen
                ELSE {s \in pos.seen : s.tx >= x}
        fresh == IF Variant = "no-prune" THEN consumed
                 ELSE {r \in consumed : r.tx >= x}
    IN [x |-> x,
        seen |-> IF Variant \in {"naive-ulid-cursor", "drop-seen"}
                 THEN {} ELSE kept \cup fresh]

(* The consumer is handed a cursor. It keeps it or not, so any cursor it was
   ever handed can be the one it resumes from. *)
Hand(p, g) ==
    \E keep \in BOOLEAN :
        stored' = IF keep THEN [has |-> TRUE, pos |-> p, got |-> g] ELSE stored

(* The ghosts are tracked only by the variants that check them, so they do
   not multiply the states of every other check. *)

(* For the comment on position: a seen event of a transaction that was not in
   flight when the boundary was taken, other than the boundary's. *)
Outside(p) ==
    /\ Variant = "seen-comment"
    /\ \E s \in p.seen : s.tx \notin flight /\ s.tx /= p.x
InFlightNow == IF Variant = "seen-comment" THEN Running ELSE {}

(* An event sent after one with a higher id: what the cursor exists for. *)
Late(r) ==
    /\ Variant = "late-low-id"
    /\ got /= {}
    /\ r.id < SetMax({q.id : q \in got})

-----------------------------------------------------------------------------
(* The stream. *)

(* WatchEvents with no cursor: origin takes the boundary, then the rows, in
   two statements of one READ COMMITTED transaction. *)
OpenBoundary ==
    /\ pc = "closed"
    /\ pc' = "obound"
    /\ \E ps \in PageSizes : psz' = ps
    /\ snap' = Boundary
    /\ flight' = InFlightNow
    /\ UNCHANGED <<db, page, k, pos, got, stored, retreated, outside, late>>

OpenRows ==
    /\ pc = "obound"
    /\ LET p == OriginPos IN
       /\ pos' = p
       /\ outside' = (outside \/ Outside(p))
       /\ Hand(p, Visible)
    /\ got' = Visible
    /\ pc' = "idle"
    /\ UNCHANGED <<db, psz, snap, page, k, flight, retreated, late>>

(* read: the boundary, then the page, again two statements. *)
ReadBoundary ==
    /\ pc = "idle"
    /\ pc' = "rbound"
    /\ snap' = IF Variant = "boundary-after-rows" THEN 0 ELSE Boundary
    /\ flight' = InFlightNow
    /\ UNCHANGED <<db, psz, page, k, pos, got, stored, retreated, outside, late>>

ReadPage ==
    /\ pc = "rbound"
    /\ page' = FirstN(Sorted({r \in Visible : Matches(pos, r)}), psz)
    /\ pc' = IF Variant = "boundary-after-rows" THEN "late" ELSE "page"
    /\ k' = 0
    /\ UNCHANGED <<db, psz, snap, pos, got, stored, ghosts>>

BoundaryTakenLate ==
    /\ pc = "late"
    /\ pc' = "page"
    /\ snap' = Boundary
    /\ flight' = InFlightNow
    /\ UNCHANGED <<db, psz, page, k, pos, got, stored, retreated, outside, late>>

(* send(event, cursor after it): one row of the page and the cursor after it. *)
Delivers ==
    /\ pc = "page" /\ k < Len(page)
    /\ LET r == page[k + 1]
           p == AfterPos(k + 1) IN
       /\ got' = got \cup {r}
       /\ Hand(p, got \cup {r})
       /\ retreated' = (retreated \/ p.x < pos.x)
       /\ outside' = (outside \/ Outside(p))
       /\ late' = (late \/ Late(r))
    /\ k' = k + 1
    /\ UNCHANGED <<db, pc, psz, snap, page, pos, flight>>

(* w.pos = after(b, len(b.events)), and a quiet stream may hand out a cursor
   for it. *)
PageDone ==
    /\ pc = "page" /\ k = Len(page)
    /\ LET p == AfterPos(k) IN
       /\ pos' = p
       /\ retreated' = (retreated \/ p.x < pos.x)
       /\ outside' = (outside \/ Outside(p))
       /\ IF page = <<>> THEN Hand(p, got) ELSE UNCHANGED stored
    /\ pc' = "idle"
    /\ snap' = 0
    /\ page' = <<>>
    /\ k' = 0
    /\ flight' = {}
    /\ UNCHANGED <<db, psz, got, late>>

(* The consumer stops, mid-page or not, and resumes from the last cursor it
   kept, with a page size of its choosing. *)
Resumes ==
    /\ stored.has
    /\ pos' = stored.pos
    /\ got' = stored.got
    /\ pc' = "idle"
    /\ \E ps \in PageSizes : psz' = ps
    /\ snap' = 0
    /\ page' = <<>>
    /\ k' = 0
    /\ flight' = {}
    /\ UNCHANGED <<db, stored, retreated, outside, late>>

Next ==
    \/ \E w \in Writers :
        TakesXid(w) \/ Mints(w) \/ Inserts(w) \/ Commits(w) \/ Aborts(w)
    \/ OpenBoundary \/ OpenRows
    \/ ReadBoundary \/ ReadPage \/ BoundaryTakenLate
    \/ Delivers \/ PageDone \/ Resumes

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* What a read from position p finds, if the consumer holds g: every event
   that is or may become committed is held, or is returned by the query. *)
Owed(p, g) == \A r \in Live : r \in g \/ Matches(p, r)

(* The position the stream holds loses no event. *)
NoSkippedEvent == pc /= "closed" => Owed(pos, got)

(* Nor does the cursor the consumer resumes from, whichever it was handed. *)
ResumeLosesNothing == stored.has => Owed(stored.pos, stored.got)

(* A read from a position returns no event the position already accounts for.
   Mid-page the stream's own position is the page's first, which does not yet
   account for the rows sent. *)
Replays(p, g) == \E r \in g : Matches(p, r)
NoRedelivery ==
    /\ pc \notin {"closed", "page"} => ~Replays(pos, got)
    /\ stored.has => ~Replays(stored.pos, stored.got)

(* decodeCursor refuses a seen event below the boundary, so a cursor handed
   out with one cannot be resumed from. *)
Decodes(p) == \A s \in p.seen : s.tx >= p.x
SeenAboveBoundary ==
    /\ pc /= "closed" => Decodes(pos)
    /\ stored.has => Decodes(stored.pos)

(* The boundary only advances. *)
BoundaryNeverRetreats == ~retreated

(* watch.go: the seen set "is the events of transactions that were in flight
   when the position was taken". *)
SeenOnlyInFlight == ~outside

(* The case the cursor exists for happens: an event with a lower id is sent
   after one with a higher id. *)
NoLateLowId == ~late
=============================================================================
