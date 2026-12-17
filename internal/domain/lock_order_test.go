package domain_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// Two transactions that lock a node's row and its lease's row in opposite
// orders deadlock, and PostgreSQL kills one of them. Each crossing below
// pauses one write just after the statement that takes its first lock,
// sends the other against it, waits until the second is waiting on a lock
// or done, and lets the first go on. No write waits on a node while it
// holds a lease, so neither may fail with a deadlock. See the Lock order
// section of docs/domain-model.md.

// crossing is two writes against one node: first, paused after the
// statement containing pause, and second, sent while first is paused.
type crossing struct {
	pause  string
	first  func(*store.Store) error
	second func() error
	// meanwhile, when set, runs while first is paused and before second
	// is sent.
	meanwhile func()
	// check judges both outcomes once both have ended.
	check func(first, second error)
	// passes requires second to finish while first is still paused.
	passes bool
	// waits requires second to wait on a lock first holds.
	waits bool
}

// lockWaiters counts the sessions on the spec's database waiting for a
// lock another session holds.
func (g *graph) lockWaiters(ctx context.Context) int {
	GinkgoHelper()
	var n int
	Expect(g.s.Pool().QueryRow(ctx,
		`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)).To(Succeed())
	return n
}

// deadlocked reports whether PostgreSQL ended err's transaction as one
// side of a deadlock.
func deadlocked(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

const (
	pauseLockNode    = "-- name: LockNode :exec"
	pauseRenewLease  = "-- name: RenewLease :one"
	pauseClaimLock   = "SKIP LOCKED"
	pauseExpireLease = "-- name: ExpireLeases :many"
	pauseCreateEvent = "-- name: CreateEvent :one"
)

// The node every crossing contends for.
const (
	contestedNumber = 5
	contested       = "#5"
)

var _ = Describe("Lock order", Label(testsupport.DBLabel), func() {
	var (
		s      *store.Store
		g      *graph
		worker domain.Actor
		// owner is a user, whom the default policy lets write any node,
		// so a crossing can write nodes the worker's lease does not cover.
		owner domain.Actor
	)

	BeforeEach(func(ctx SpecContext) {
		s = store.FromPool(pg.Database(ctx))
		g = newGraph(ctx, s)
		worker = g.agent(ctx)
		owner = g.principal(ctx)
	})

	// claimed lays the contested node and claims it as the worker.
	claimed := func(ctx context.Context) *domain.Claimed {
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, contestedNumber, nil) })
		return g.mustClaim(ctx, worker, claimReq("claim", time.Hour))
	}
	// expiredLeaseOn lays the contested node under a lease whose TTL has
	// passed and which nothing has released yet.
	expiredLeaseOn := func(ctx context.Context) store.Lease {
		c := claimed(ctx)
		g.age(ctx, c.Lease.ID, 2*time.Hour, -time.Minute)
		return c.Lease
	}
	heartbeat := func(ctx context.Context, through *store.Store, leaseID string) error {
		_, err := domain.Heartbeat(ctx, through, pol, g.org, worker, "heartbeat", leaseID, time.Hour)
		return err
	}
	patch := func(ctx context.Context, through *store.Store, leaseID string, op domain.Op) error {
		_, err := domain.Apply(ctx, through, pol, g.org, worker, domain.Patch{
			RequestID: "patch", Project: "platform", LeaseID: leaseID, Ops: []domain.Op{op},
		})
		return err
	}
	reap := func(ctx context.Context, through *store.Store) error {
		_, err := domain.Reap(ctx, through, pol, 0)
		return err
	}
	claim := func(ctx context.Context, through *store.Store) (*domain.Claimed, error) {
		return domain.Claim(ctx, through, pol, g.org, worker, claimReq("reclaim", time.Hour))
	}
	claimNamed := func(ctx context.Context, through *store.Store) (*domain.Claimed, error) {
		return domain.ClaimNode(ctx, through, pol, g.org, worker, claimNodeReq("named", contested))
	}
	// lay commits nodes of the spec's project.
	lay := func(ctx context.Context, numbers ...int64) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) {
			for _, n := range numbers {
				g.node(ctx, tx, n, nil)
			}
		})
	}
	apply := func(ctx context.Context, through *store.Store, who domain.Actor, requestID, leaseID string, ops ...domain.Op) error {
		_, err := domain.Apply(ctx, through, pol, g.org, who, domain.Patch{
			RequestID: requestID, Project: "platform", LeaseID: leaseID, Ops: ops,
		})
		return err
	}
	// leased reports whether ref has an unreleased lease.
	leased := func(ctx context.Context, ref string) bool {
		GinkgoHelper()
		_, err := s.Queries().GetUnreleasedLease(ctx, store.GetUnreleasedLeaseParams{OrgID: g.org, NodeID: g.id(ref)})
		if errors.Is(err, store.ErrNoRows) {
			return false
		}
		Expect(err).NotTo(HaveOccurred())
		return true
	}
	isReady := func(ctx context.Context, ref string) (ready bool) {
		GinkgoHelper()
		Expect(s.WithTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
			ready, err = tx.IsReady(ctx, g.org, g.id(ref))
			return err
		})).To(Succeed())
		return ready
	}

	// cross runs one crossing: it pauses first after its pause statement,
	// sends second, waits until second is waiting on a lock or done (or,
	// for a crossing that must pass, done), lets first go on, and judges
	// both once both have ended. A second write that waited on a lock is
	// reported, so a crossing can say that it serialized.
	cross := func(ctx context.Context, c crossing) {
		GinkgoHelper()
		hold := newPauser(c.pause)
		traced := tracedStore(ctx, s.Pool(), hold)
		var let sync.Once
		letGo := func() { let.Do(func() { close(hold.release) }) }
		DeferCleanup(letGo)

		By("given the first write paused holding its first lock")
		firstDone := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			firstDone <- c.first(traced)
		}()
		Eventually(hold.reached, 5*time.Second).Should(BeClosed())
		if c.meanwhile != nil {
			c.meanwhile()
		}

		By("when the second write arrives")
		var secondErr error
		secondDone := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(secondDone)
			secondErr = c.second()
		}()
		waited := false
		if c.passes {
			Eventually(secondDone, 5*time.Second).Should(BeClosed(), "the second write waited on the paused first")
		} else {
			Eventually(func() bool {
				select {
				case <-secondDone:
					return true
				default:
					waited = g.lockWaiters(ctx) > 0
					return waited
				}
			}, 5*time.Second, 10*time.Millisecond).Should(BeTrue())
		}
		if c.waits {
			Expect(waited).To(BeTrue(), "the second write finished beside the paused first")
		}
		letGo()

		By("then both end, and neither as a deadlock victim")
		var firstErr error
		Eventually(firstDone, 10*time.Second).Should(Receive(&firstErr))
		Eventually(secondDone, 10*time.Second).Should(BeClosed())
		Expect(deadlocked(firstErr)).To(BeFalse(), "first write: %v", firstErr)
		Expect(deadlocked(secondErr)).To(BeFalse(), "second write: %v", secondErr)
		c.check(firstErr, secondErr)
	}

	DescribeTable("a lease write crossing a node write ends without a deadlock",
		func(ctx SpecContext, arm func(context.Context) crossing) { cross(ctx, arm(ctx)) },

		Entry("a completion holds the node when its heartbeat lands", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause:  pauseLockNode,
				first:  func(t *store.Store) error { return patch(ctx, t, lease.ID, complete(contested, "Done")) },
				second: func() error { return heartbeat(ctx, s, lease.ID) },
				check: func(completion, beat error) {
					Expect(completion).NotTo(HaveOccurred())
					Expect(beat).To(MatchError(domain.ErrLeaseNotLive), "the completion released the lease first")
					Expect(*g.getLease(ctx, lease.ID).ReleaseReason).To(Equal(domain.ReleaseComplete))
				},
			}
		}),

		Entry("a heartbeat holds the lease when its completion lands", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause:  pauseRenewLease,
				first:  func(t *store.Store) error { return heartbeat(ctx, t, lease.ID) },
				second: func() error { return patch(ctx, s, lease.ID, complete(contested, "Done")) },
				check: func(beat, completion error) {
					Expect(beat).NotTo(HaveOccurred())
					Expect(completion).NotTo(HaveOccurred())
					Expect(*g.getLease(ctx, lease.ID).ReleaseReason).To(Equal(domain.ReleaseComplete))
				},
			}
		}),

		Entry("a usage report holds the node when its heartbeat lands", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause:  pauseLockNode,
				first:  func(t *store.Store) error { return patch(ctx, t, lease.ID, reportUsage(contested, "opus", 10, 5)) },
				second: func() error { return heartbeat(ctx, s, lease.ID) },
				check: func(report, beat error) {
					Expect(report).NotTo(HaveOccurred())
					Expect(beat).NotTo(HaveOccurred())
					Expect(g.usage(ctx, contested)).To(HaveLen(1))
				},
			}
		}),

		Entry("a heartbeat holds the lease when a usage report lands", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause:  pauseRenewLease,
				first:  func(t *store.Store) error { return heartbeat(ctx, t, lease.ID) },
				second: func() error { return patch(ctx, s, lease.ID, reportUsage(contested, "opus", 10, 5)) },
				check: func(beat, report error) {
					Expect(beat).NotTo(HaveOccurred())
					Expect(report).NotTo(HaveOccurred())
					Expect(g.usage(ctx, contested)).To(HaveLen(1))
				},
			}
		}),

		Entry("a patch holds the node when its lease expires and the reaper runs", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause: pauseLockNode,
				first: func(t *store.Store) error { return patch(ctx, t, lease.ID, update(contested, "Retitled")) },
				// The lease expires after the patch began, so the patch's
				// fenced renewal, judged at its transaction's start, still
				// matches the lease the reaper is releasing.
				meanwhile: func() {
					_, err := s.Pool().Exec(ctx, `UPDATE leases SET expires_at = clock_timestamp() WHERE id = $1`, lease.ID)
					Expect(err).NotTo(HaveOccurred())
				},
				second: func() error { return reap(ctx, s) },
				check: func(write, reaped error) {
					Expect(write).NotTo(HaveOccurred())
					Expect(reaped).NotTo(HaveOccurred())
					Expect(g.getNode(ctx, contested).Title).To(Equal("Retitled"))
					Expect(g.getLease(ctx, lease.ID).ReleasedAt).To(BeNil(), "the reaper left the node it could not lock")
				},
			}
		}),

		Entry("a heartbeat holds the node when its lease expires and the reaper runs", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause: pauseLockNode,
				first: func(t *store.Store) error { return heartbeat(ctx, t, lease.ID) },
				meanwhile: func() {
					_, err := s.Pool().Exec(ctx, `UPDATE leases SET expires_at = clock_timestamp() WHERE id = $1`, lease.ID)
					Expect(err).NotTo(HaveOccurred())
				},
				second: func() error { return reap(ctx, s) },
				check: func(beat, reaped error) {
					Expect(beat).NotTo(HaveOccurred())
					Expect(reaped).NotTo(HaveOccurred())
					Expect(g.getLease(ctx, lease.ID).ReleasedAt).To(BeNil(), "the reaper left the node it could not lock")
				},
			}
		}),

		Entry("a claim holds a node whose expired lease the reaper is releasing", func(ctx context.Context) crossing {
			expired := expiredLeaseOn(ctx)
			var c *domain.Claimed
			return crossing{
				pause: pauseClaimLock,
				first: func(t *store.Store) (err error) {
					c, err = claim(ctx, t)
					return err
				},
				second: func() error { return reap(ctx, s) },
				check: func(claimErr, reaped error) {
					Expect(claimErr).NotTo(HaveOccurred())
					Expect(reaped).NotTo(HaveOccurred())
					Expect(c).NotTo(BeNil())
					Expect(c.Lease.ID).NotTo(Equal(expired.ID))
					Expect(*g.getLease(ctx, expired.ID).ReleaseReason).To(Equal(domain.ReleaseExpired))
					Expect(g.expireEvents(ctx, contested)).To(Equal(1))
				},
			}
		}),

		Entry("the reaper holds an expired lease when a claim reaches its node", func(ctx context.Context) crossing {
			expired := expiredLeaseOn(ctx)
			return crossing{
				pause:  pauseExpireLease,
				first:  func(t *store.Store) error { return reap(ctx, t) },
				second: func() error { _, err := claim(ctx, s); return err },
				check: func(reaped, claimErr error) {
					Expect(reaped).NotTo(HaveOccurred())
					Expect(claimErr).NotTo(HaveOccurred())
					Expect(*g.getLease(ctx, expired.ID).ReleaseReason).To(Equal(domain.ReleaseExpired))
					Expect(g.expireEvents(ctx, contested)).To(Equal(1))
				},
			}
		}),

		Entry("the reaper holds an expired lease when a claim naming its node arrives", func(ctx context.Context) crossing {
			expiredLeaseOn(ctx)
			return crossing{
				pause: pauseExpireLease, waits: true,
				first:  func(t *store.Store) error { return reap(ctx, t) },
				second: func() error { _, err := claimNamed(ctx, s); return err },
				check: func(reapErr, claimErr error) {
					Expect(reapErr).NotTo(HaveOccurred())
					Expect(claimErr).NotTo(HaveOccurred())
					Expect(g.expireEvents(ctx, contested)).To(Equal(1))
				},
			}
		}),

		Entry("a completion that goes on to another node crosses a write to that node under the same lease", func(ctx context.Context) crossing {
			lay(ctx, contestedNumber)
			lease := g.mustClaim(ctx, owner, claimReq("claim", time.Hour)).Lease
			lay(ctx, 6)
			return crossing{
				pause: pauseLockNode,
				first: func(t *store.Store) error { return apply(ctx, t, owner, "update", lease.ID, update("#6", "First")) },
				second: func() error {
					return apply(ctx, s, owner, "complete", lease.ID, complete(contested, "Done"), update("#6", "Second"))
				},
				check: func(write, completion error) {
					Expect(write).NotTo(HaveOccurred())
					Expect(completion).NotTo(HaveOccurred())
					Expect(g.getNode(ctx, "#6").Title).To(Equal("Second"))
					Expect(*g.getLease(ctx, lease.ID).ReleaseReason).To(Equal(domain.ReleaseComplete))
				},
			}
		}),

		Entry("a heartbeat that waited on a renewing write records the lease that write left", func(ctx context.Context) crossing {
			g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, contestedNumber, nil) })
			lease := g.mustClaim(ctx, worker, claimReq("claim", time.Minute)).Lease
			var beat *domain.LeaseChange
			return crossing{
				pause: pauseLockNode,
				first: func(t *store.Store) error { return patch(ctx, t, lease.ID, update(contested, "Retitled")) },
				second: func() (err error) {
					beat, err = domain.Heartbeat(ctx, s, pol, g.org, worker, "heartbeat", lease.ID, time.Minute)
					return err
				},
				waits: true,
				check: func(write, beatErr error) {
					Expect(write).NotTo(HaveOccurred())
					Expect(beatErr).NotTo(HaveOccurred())
					Expect(beat.Events).To(HaveLen(1))
					var before store.Lease
					Expect(json.Unmarshal(beat.Events[0].Before, &before)).To(Succeed())
					Expect(before.ExpiresAt).To(BeTemporally(">", lease.ExpiresAt.Add(10*time.Minute)),
						"the write renewed the lease to its default TTL before the heartbeat read it")
				},
			}
		}),
	)

	// A comment, an estimate or an edge out of a node references the node
	// and so locks its row FOR KEY SHARE, which a lease write's node lock
	// must not wait on.
	DescribeTable("a lease write passes a write that only references its node",
		func(ctx SpecContext, arm func(context.Context) crossing) { cross(ctx, arm(ctx)) },

		Entry("a heartbeat passes a comment", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause: pauseCreateEvent, passes: true,
				first: func(t *store.Store) error {
					return apply(ctx, t, owner, "note", "", addComment("", contested, "a note"))
				},
				second: func() error { return heartbeat(ctx, s, lease.ID) },
				check: func(note, beat error) {
					Expect(note).NotTo(HaveOccurred())
					Expect(beat).NotTo(HaveOccurred())
				},
			}
		}),

		Entry("a heartbeat passes an estimate", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause: pauseCreateEvent, passes: true,
				first: func(t *store.Store) error {
					return apply(ctx, t, owner, "guess", "", estimate(contested, "opus", 10, 5, "a guess"))
				},
				second: func() error { return heartbeat(ctx, s, lease.ID) },
				check: func(guess, beat error) {
					Expect(guess).NotTo(HaveOccurred())
					Expect(beat).NotTo(HaveOccurred())
				},
			}
		}),

		Entry("a heartbeat passes an edge out of its node", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			lay(ctx, 6)
			return crossing{
				pause: pauseCreateEvent, passes: true,
				first:  func(t *store.Store) error { return apply(ctx, t, owner, "link", "", addEdge(contested, "#6")) },
				second: func() error { return heartbeat(ctx, s, lease.ID) },
				check: func(link, beat error) {
					Expect(link).NotTo(HaveOccurred())
					Expect(beat).NotTo(HaveOccurred())
				},
			}
		}),

		Entry("a release passes a comment", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause: pauseCreateEvent, passes: true,
				first: func(t *store.Store) error {
					return apply(ctx, t, owner, "note", "", addComment("", contested, "a note"))
				},
				second: func() error {
					_, err := domain.Release(ctx, s, pol, g.org, worker, "release", lease.ID, domain.ReleaseGate, "")
					return err
				},
				check: func(note, release error) {
					Expect(note).NotTo(HaveOccurred())
					Expect(release).NotTo(HaveOccurred())
				},
			}
		}),

		Entry("the reaper expires a lease whose node has a comment in flight", func(ctx context.Context) crossing {
			expired := expiredLeaseOn(ctx)
			return crossing{
				pause: pauseCreateEvent, passes: true,
				first: func(t *store.Store) error {
					return apply(ctx, t, owner, "note", "", addComment("", contested, "a note"))
				},
				second: func() error { return reap(ctx, s) },
				check: func(note, reaped error) {
					Expect(note).NotTo(HaveOccurred())
					Expect(reaped).NotTo(HaveOccurred())
					Expect(g.getLease(ctx, expired.ID).ReleaseReason).To(HaveValue(Equal(domain.ReleaseExpired)))
				},
			}
		}),
	)

	It("the reaper fills its page past a lease whose node a writer holds", func(ctx SpecContext) {
		lay(ctx, contestedNumber, 6)
		busy := g.mustClaim(ctx, worker, claimReq("claim-1", time.Hour)).Lease
		free := g.mustClaim(ctx, worker, claimReq("claim-2", time.Hour)).Lease
		if busy.NodeID != g.id(contested) {
			busy, free = free, busy
		}
		g.age(ctx, busy.ID, 2*time.Hour, -2*time.Minute)
		g.age(ctx, free.ID, 2*time.Hour, -time.Minute)
		var reaped []domain.Reaped
		cross(ctx, crossing{
			pause: pauseLockNode, passes: true,
			// The owner's write holds the node of the lease that expired
			// first, so a page of one lease starts at it.
			first: func(t *store.Store) error { return apply(ctx, t, owner, "retitle", "", update(contested, "Retitled")) },
			second: func() (err error) {
				reaped, err = domain.Reap(ctx, s, pol, 1)
				return err
			},
			check: func(write, reapErr error) {
				Expect(write).NotTo(HaveOccurred())
				Expect(reapErr).NotTo(HaveOccurred())
				Expect(reaped).To(HaveLen(1))
				Expect(reaped[0].Expired).To(ConsistOf(HaveField("ID", free.ID)))
				Expect(g.getLease(ctx, busy.ID).ReleaseReason).To(HaveValue(Equal(domain.ReleaseExpired)))
				Expect(g.expireEvents(ctx, contested)).To(Equal(1))
				Expect(ops(g.eventsFor(ctx, "retitle"))).To(ContainElement(domain.OpExpireLease),
					"the reaper left the lease, and the owner's write released it")
			},
		})
	})

	// A write that inserts a row referencing a node, and a write that
	// holds that node. The ones that must serialize lock the node
	// themselves; the rest commit in either order to the same graph.
	DescribeTable("a write that references a node crossing a write that holds it",
		func(ctx SpecContext, arm func(context.Context) crossing) { cross(ctx, arm(ctx)) },

		Entry("a child filed under a node waits for its completion", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause: pauseLockNode, waits: true,
				first: func(t *store.Store) error { return patch(ctx, t, lease.ID, complete(contested, "Done")) },
				second: func() error {
					return apply(ctx, s, owner, "file", "", domain.Op{CreateNode: &domain.CreateNode{Title: "Child", Parent: contested}})
				},
				check: func(completion, file error) {
					Expect(completion).NotTo(HaveOccurred())
					Expect(file).NotTo(HaveOccurred())
					Expect(g.getNode(ctx, contested).Status).To(Equal("done"))
				},
			}
		}),

		Entry("a blocker added to a node waits for its completion", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			lay(ctx, 6)
			return crossing{
				pause: pauseLockNode, waits: true,
				first:  func(t *store.Store) error { return patch(ctx, t, lease.ID, complete(contested, "Done")) },
				second: func() error { return apply(ctx, s, owner, "block", "", addEdge("#6", contested)) },
				check: func(completion, block error) {
					Expect(completion).NotTo(HaveOccurred())
					Expect(block).NotTo(HaveOccurred())
				},
			}
		}),

		Entry("an edge out of a completing node leaves what it blocks ready", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			lay(ctx, 6)
			return crossing{
				pause:  pauseLockNode,
				first:  func(t *store.Store) error { return patch(ctx, t, lease.ID, complete(contested, "Done")) },
				second: func() error { return apply(ctx, s, owner, "link", "", addEdge(contested, "#6")) },
				check: func(completion, link error) {
					Expect(completion).NotTo(HaveOccurred())
					Expect(link).NotTo(HaveOccurred())
					Expect(isReady(ctx, "#6")).To(BeTrue())
				},
			}
		}),

		Entry("a comment on a completing node lands beside the completion", func(ctx context.Context) crossing {
			lease := claimed(ctx).Lease
			return crossing{
				pause:  pauseLockNode,
				first:  func(t *store.Store) error { return patch(ctx, t, lease.ID, complete(contested, "Done")) },
				second: func() error { return apply(ctx, s, owner, "note", "", addComment("", contested, "a note")) },
				check: func(completion, note error) {
					Expect(completion).NotTo(HaveOccurred())
					Expect(note).NotTo(HaveOccurred())
					Expect(g.getNode(ctx, contested).Status).To(Equal("done"))
				},
			}
		}),

		Entry("a claim passes over a node being held", func(ctx context.Context) crossing {
			lay(ctx, contestedNumber)
			var c *domain.Claimed
			return crossing{
				pause: pauseLockNode, passes: true,
				first: func(t *store.Store) error {
					return apply(ctx, t, owner, "park", "", domain.Op{HoldNode: &domain.HoldNode{Node: contested, Reason: "parked"}})
				},
				second: func() (err error) { c, err = claim(ctx, s); return err },
				check: func(park, claimErr error) {
					Expect(park).NotTo(HaveOccurred())
					Expect(claimErr).NotTo(HaveOccurred())
					Expect(c).To(BeNil())
					Expect(leased(ctx, contested)).To(BeFalse())
				},
			}
		}),

		Entry("a claim passes over a node being completed", func(ctx context.Context) crossing {
			lay(ctx, contestedNumber)
			var c *domain.Claimed
			return crossing{
				pause: pauseLockNode, passes: true,
				first:  func(t *store.Store) error { return apply(ctx, t, owner, "finish", "", complete(contested, "Done")) },
				second: func() (err error) { c, err = claim(ctx, s); return err },
				check: func(completion, claimErr error) {
					Expect(completion).NotTo(HaveOccurred())
					Expect(claimErr).NotTo(HaveOccurred())
					Expect(c).To(BeNil())
					Expect(leased(ctx, contested)).To(BeFalse())
				},
			}
		}),

		Entry("a claim naming a node waits while it is being held, then is refused for the hold", func(ctx context.Context) crossing {
			lay(ctx, contestedNumber)
			return crossing{
				pause: pauseLockNode, waits: true,
				first: func(t *store.Store) error {
					return apply(ctx, t, owner, "park", "", domain.Op{HoldNode: &domain.HoldNode{Node: contested, Reason: "parked"}})
				},
				second: func() error { _, err := claimNamed(ctx, s); return err },
				check: func(park, claimErr error) {
					Expect(park).NotTo(HaveOccurred())
					Expect(refusal(claimErr)).To(HaveExactElements(BeReason(domain.ReasonHeld)))
					Expect(leased(ctx, contested)).To(BeFalse())
				},
			}
		}),

		Entry("a claim for the next node passes over one being claimed by name", func(ctx context.Context) crossing {
			lay(ctx, contestedNumber)
			var c *domain.Claimed
			return crossing{
				pause: pauseLockNode, passes: true,
				first:  func(t *store.Store) error { _, err := claimNamed(ctx, t); return err },
				second: func() (err error) { c, err = claim(ctx, s); return err },
				check: func(named, claimErr error) {
					Expect(named).NotTo(HaveOccurred())
					Expect(claimErr).NotTo(HaveOccurred())
					Expect(c).To(BeNil())
					Expect(leased(ctx, contested)).To(BeTrue())
				},
			}
		}),
	)
})
