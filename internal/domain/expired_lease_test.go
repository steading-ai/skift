package domain_test

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// now() is the time a transaction began, so a holder's write that began
// before its lease expired still judges the lease live afterwards. Each
// spec lets a real TTL pass inside that window. See the Fencing section of
// docs/domain-model.md and the lease-fencing skill.
var _ = Describe("A write to a node whose lease has expired", Label(testsupport.DBLabel), func() {
	const ttl = 1500 * time.Millisecond

	var (
		s             *store.Store
		g             *graph
		worker, owner domain.Actor
		lease         store.Lease
	)

	BeforeEach(func(ctx SpecContext) {
		s = store.FromPool(pg.Database(ctx))
		g = newGraph(ctx, s)
		worker, owner = g.agent(ctx), g.principal(ctx)
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, contestedNumber, nil) })
		lease = g.mustClaim(ctx, worker, claimReq("claim", ttl)).Lease
	})

	// begin starts write and returns once it has paused after the
	// statement containing pause and the lease has then expired. finish
	// lets it go on and returns its outcome.
	begin := func(ctx context.Context, pause string, write func(*store.Store) error) (finish func() error) {
		GinkgoHelper()
		hold := newPauser(pause)
		traced := tracedStore(ctx, s.Pool(), hold)
		var once sync.Once
		letGo := func() { once.Do(func() { close(hold.release) }) }
		DeferCleanup(letGo)
		done := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			done <- write(traced)
		}()
		Eventually(hold.reached, 5*time.Second).Should(BeClosed())
		Eventually(func() int { return g.liveLeases(ctx) }, 5*time.Second, 20*time.Millisecond).Should(BeZero())
		return func() error {
			GinkgoHelper()
			letGo()
			var err error
			Eventually(done, 10*time.Second).Should(Receive(&err))
			return err
		}
	}
	workerPatch := func(ctx context.Context, through *store.Store, op domain.Op) error {
		_, err := domain.Apply(ctx, through, pol, g.org, worker, domain.Patch{
			RequestID: "worker", Project: "platform", LeaseID: lease.ID, Ops: []domain.Op{op},
		})
		return err
	}

	It("keeps a heartbeat that began before the expiry from renewing it", func(ctx SpecContext) {
		finish := begin(ctx, "-- name: GetLiveLease :one", func(t *store.Store) error {
			_, err := domain.Heartbeat(ctx, t, pol, g.org, worker, "heartbeat", lease.ID, time.Hour)
			return err
		})
		g.mustApply(ctx, owner, "complete", complete(contested, "Done by hand"))

		Expect(finish()).To(MatchError(domain.ErrLeaseNotLive))
		Expect(g.liveLeases(ctx)).To(BeZero())
		Expect(*g.getLease(ctx, lease.ID).ReleaseReason).To(Equal(domain.ReleaseExpired))
		g.mustApply(ctx, owner, "reopen", reopen(contested, "More to do"))
	})

	It("keeps a patch that began before the expiry from overwriting it", func(ctx SpecContext) {
		finish := begin(ctx, "-- name: GetLiveLease :one", func(t *store.Store) error {
			return workerPatch(ctx, t, update(contested, "Worker's title"))
		})
		g.mustApply(ctx, owner, "update", update(contested, "Owner's title"))

		Expect(finish()).To(MatchError(domain.ErrLeaseNotLive))
		Expect(g.getNode(ctx, contested).Title).To(Equal("Owner's title"))
	})

	It("records the expiry once, beside the write", func(ctx SpecContext) {
		Eventually(func() int { return g.liveLeases(ctx) }, 5*time.Second, 20*time.Millisecond).Should(BeZero())
		g.mustApply(ctx, owner, "update", update(contested, "First"), update(contested, "Second"))

		Expect(ops(g.eventsFor(ctx, "update"))).To(Equal([]string{
			domain.OpUpdateNode, domain.OpUpdateNode, domain.OpExpireLease,
		}))
	})

	It("is refused when the lease was renewed while it waited", func(ctx SpecContext) {
		// A comment renews the lease the patch carries without locking the
		// node, so the owner's write can pass the fence while that renewal
		// is in flight.
		finish := begin(ctx, "-- name: ExtendLease :one", func(t *store.Store) error {
			return workerPatch(ctx, t, domain.Op{AddComment: &domain.AddComment{Node: contested, Body: "Still on it"}})
		})

		refused := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			_, err := g.apply(ctx, owner, "update", update(contested, "Owner's title"))
			refused <- err
		}()
		Eventually(func() int { return g.lockWaiters(ctx) }, 5*time.Second, 10*time.Millisecond).Should(BeNumerically(">", 0))

		Expect(finish()).To(Succeed())
		var err error
		Eventually(refused, 10*time.Second).Should(Receive(&err))
		Expect(err).To(MatchError(domain.ErrLeaseRequired))
		Expect(g.getNode(ctx, contested).Title).NotTo(Equal("Owner's title"))
		Expect(g.liveLeases(ctx)).To(Equal(1))
	})
})
