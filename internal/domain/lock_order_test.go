package domain_test

import (
	"context"
	"errors"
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
// or done, and lets the first go on. Every write locks the node before the
// lease, so neither may fail with a deadlock. See the Lock order section
// of docs/domain-model.md.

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
	)

	BeforeEach(func(ctx SpecContext) {
		s = store.FromPool(pg.Database(ctx))
		g = newGraph(ctx, s)
		worker = g.agent(ctx)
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

	DescribeTable("a lease write crossing a node write ends without a deadlock",
		func(ctx SpecContext, arm func(context.Context) crossing) {
			c := arm(ctx)
			hold := newPauser(c.pause)
			traced := tracedStore(ctx, s.Pool(), hold)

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

			By("when the second write arrives and waits on it, or finishes")
			var secondErr error
			secondDone := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(secondDone)
				secondErr = c.second()
			}()
			Eventually(func() bool {
				select {
				case <-secondDone:
					return true
				default:
					return g.lockWaiters(ctx) > 0
				}
			}, 5*time.Second, 10*time.Millisecond).Should(BeTrue())
			close(hold.release)

			By("then both end, and neither as a deadlock victim")
			var firstErr error
			Eventually(firstDone, 10*time.Second).Should(Receive(&firstErr))
			Eventually(secondDone, 10*time.Second).Should(BeClosed())
			Expect(deadlocked(firstErr)).To(BeFalse(), "first write: %v", firstErr)
			Expect(deadlocked(secondErr)).To(BeFalse(), "second write: %v", secondErr)
			c.check(firstErr, secondErr)
		},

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
	)
})
