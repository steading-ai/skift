package domain_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// claimNodeReq is a claim of one node of the spec's project.
func claimNodeReq(requestID, ref string) domain.ClaimNodeRequest {
	return domain.ClaimNodeRequest{RequestID: requestID, Project: "platform", Node: ref, Harness: "spec", AgentRef: "spec"}
}

// refusal is the reasons a claim was refused for, requiring that it was.
func refusal(err error) []domain.Reason {
	GinkgoHelper()
	var refused *domain.NotClaimableError
	Expect(errors.As(err, &refused)).To(BeTrue(), "expected a refusal, got %v", err)
	return refused.Reasons
}

var _ = Describe("Claiming a named node", Label(testsupport.DBLabel), func() {
	var (
		s     *store.Store
		g     *graph
		agent domain.Actor
		user  domain.Actor
	)

	BeforeEach(func(ctx SpecContext) {
		s = store.FromPool(pg.Database(ctx))
		g = newGraph(ctx, s)
		agent, user = g.agent(ctx), g.principal(ctx)
	})

	claimNode := func(ctx context.Context, actor domain.Actor, req domain.ClaimNodeRequest) (*domain.Claimed, error) {
		return domain.ClaimNode(ctx, s, pol, g.org, actor, req)
	}

	It("An agent claims the node it names with no write before it", func(ctx SpecContext) {
		By("given a p0 node and an older p3 node, both ready")
		g.given(ctx, func(ctx context.Context, tx store.Tx) {
			g.nodeWith(ctx, tx, 1, nodeOpts{priority: "p0"})
			g.nodeWith(ctx, tx, 2, nodeOpts{priority: "p3"})
		})

		By("when the agent claims the p3 node by reference")
		c, err := claimNode(ctx, agent, claimNodeReq("claim", "#2"))

		By("then it holds a lease on that node and the p0 node is still ready")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Node.ID).To(Equal(g.id("#2")))
		Expect(c.Lease.NodeID).To(Equal(g.id("#2")))
		Expect(c.Lease.Holder).To(Equal(agent.PrincipalID))
		Expect(numbers(g.ready(ctx, domain.ReadyQuery{}))).To(Equal([]int64{1}))

		By("and the claim is the only thing the node's history records")
		Expect(ops(g.nodeEvents(ctx, "#2"))).To(Equal([]string{domain.OpClaimNode}))

		By("and the lease fences the agent's writes as any lease does")
		_, err = g.applyWithLease(ctx, agent, "work", c.Lease.ID, update("#2", "Progress"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("Exactly one of many claimants on one node wins", func(ctx SpecContext) {
		By("given two ready nodes")
		g.given(ctx, func(ctx context.Context, tx store.Tx) {
			g.node(ctx, tx, 1, nil)
			g.node(ctx, tx, 2, nil)
		})

		By("when 50 claimants name node 1 at once")
		const claimants = 50
		errs := make([]error, claimants)
		var wg sync.WaitGroup
		for i := range claimants {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = claimNode(ctx, agent, claimNodeReq(fmt.Sprintf("claim-%d", i), "#1"))
			}()
		}
		wg.Wait()

		By("then one wins and every other is refused for its lease")
		won := 0
		for _, err := range errs {
			if err == nil {
				won++
				continue
			}
			Expect(refusal(err)).To(HaveExactElements(BeReason(domain.ReasonLeased)))
		}
		Expect(won).To(Equal(1))
		all, live := g.leasesOn(ctx, "#1")
		Expect([]int{all, live}).To(Equal([]int{1, 1}))

		By("and nobody was handed node 2 instead")
		Expect(numbers(g.ready(ctx, domain.ReadyQuery{}))).To(Equal([]int64{2}))
	})

	DescribeTable("refuses a node that is not ready, saying why, and takes no other",
		func(ctx SpecContext, lay func(context.Context, store.Tx), kind domain.ReasonKind) {
			g.given(ctx, func(ctx context.Context, tx store.Tx) {
				g.node(ctx, tx, 1, nil)
				g.node(ctx, tx, 2, nil)
				lay(ctx, tx)
			})
			_, err := claimNode(ctx, agent, claimNodeReq("claim", "#1"))
			Expect(refusal(err)).To(HaveExactElements(BeReason(kind)))
			Expect(err).To(MatchError(HavePrefix("platform#1 cannot be claimed: it")))
			Expect(g.hasKey(ctx, "claim")).To(BeFalse(), "a refusal does not use the request id up")
			all, _ := g.leasesOn(ctx, "#2")
			Expect(all).To(BeZero())
		},
		Entry("closed", func(ctx context.Context, tx store.Tx) { g.setStatus(ctx, tx, "#1", "done") }, domain.ReasonNotOpen),
		Entry("blocked", func(ctx context.Context, tx store.Tx) { g.edge(ctx, tx, "#2", "#1") }, domain.ReasonBlocked),
		Entry("leased", func(ctx context.Context, tx store.Tx) { g.lease(ctx, tx, "#1", time.Hour) }, domain.ReasonLeased),
		Entry("grouping open work", func(ctx context.Context, tx store.Tx) { g.setParent(ctx, tx, "#2", "#1") }, domain.ReasonOpenChild),
		Entry("held", func(ctx context.Context, tx store.Tx) { g.hold(ctx, tx, "#1", "parked") }, domain.ReasonHeld),
		Entry("under a held node", func(ctx context.Context, tx store.Tx) {
			g.node(ctx, tx, 3, nil)
			g.setParent(ctx, tx, "#1", "#3")
			g.hold(ctx, tx, "#3", "parked")
		}, domain.ReasonHeld),
		Entry("in a held project", func(ctx context.Context, tx store.Tx) { g.holdProject(ctx, tx, g.project, "parked") }, domain.ReasonProjectHeld),
		Entry("in an archived project", func(ctx context.Context, tx store.Tx) { g.archive(ctx, tx, g.project) }, domain.ReasonArchived),
	)

	It("refuses the holder a second lease on the node it already holds", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, 1, nil) })
		first, err := claimNode(ctx, agent, claimNodeReq("first", "#1"))
		Expect(err).NotTo(HaveOccurred())
		_, err = claimNode(ctx, agent, claimNodeReq("second", "#1"))
		reasons := refusal(err)
		Expect(reasons).To(HaveLen(1))
		Expect(reasons[0].Lease.ID).To(Equal(first.Lease.ID))
	})

	It("caps the lease at the longest TTL the server grants", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, 1, nil) })
		req := claimNodeReq("claim", "#1")
		req.TTL = domain.MaxLeaseTTL + 24*time.Hour
		c, err := claimNode(ctx, agent, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Lease.ExpiresAt).To(BeTemporally("~", time.Now().Add(domain.MaxLeaseTTL), time.Minute))
	})

	It("takes a node whose lease has expired, recording the expiry first", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) {
			g.node(ctx, tx, 1, nil)
			g.lease(ctx, tx, "#1", -time.Minute)
		})
		c, err := claimNode(ctx, agent, claimNodeReq("claim", "#1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(ops(c.Events)).To(Equal([]string{domain.OpExpireLease, domain.OpClaimNode}))
	})

	It("refuses an agent a gate by policy, audits it, and lets a user take it", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.gate(ctx, tx, 1) })
		_, err := claimNode(ctx, agent, claimNodeReq("agent", "#1"))
		Expect(asDenial(err)).NotTo(BeNil(), "expected a denial, got %v", err)
		Expect(g.liveLeases(ctx)).To(BeZero())
		denials := g.denials(ctx)
		Expect(denials).To(HaveLen(1))
		Expect(denials[0].Op).To(Equal(domain.OpClaimNode))
		Expect(*denials[0].RequestID).To(Equal("agent"))

		_, err = claimNode(ctx, user, claimNodeReq("user", "#1"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("replays a repeated request id, and rejects it for another node or another kind of claim", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) {
			g.node(ctx, tx, 1, nil)
			g.node(ctx, tx, 2, nil)
		})
		first, err := claimNode(ctx, agent, claimNodeReq("req", "#1"))
		Expect(err).NotTo(HaveOccurred())
		again, err := claimNode(ctx, agent, claimNodeReq("req", "#1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Replayed).To(BeTrue())
		Expect(again.Lease).To(Equal(first.Lease))

		var conflict *domain.RequestConflictError
		_, err = claimNode(ctx, agent, claimNodeReq("req", "#2"))
		Expect(errors.As(err, &conflict)).To(BeTrue(), "got %v", err)
		_, err = g.claim(ctx, agent, claimReq("req", 0))
		Expect(errors.As(err, &conflict)).To(BeTrue(), "got %v", err)
		Expect(g.liveLeases(ctx)).To(Equal(1))
	})

	It("claims under a request id that was refused before, once the node is ready", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) {
			g.node(ctx, tx, 1, nil)
			g.node(ctx, tx, 2, nil)
			g.edge(ctx, tx, "#2", "#1")
		})
		_, err := claimNode(ctx, agent, claimNodeReq("req", "#1"))
		Expect(refusal(err)).To(HaveExactElements(BeReason(domain.ReasonBlocked)))
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.setStatus(ctx, tx, "#2", "done") })
		c, err := claimNode(ctx, agent, claimNodeReq("req", "#1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Replayed).To(BeFalse())
	})

	It("resolves its reference as every node reference is, and validates the rest", func(ctx SpecContext) {
		g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, 1, nil) })
		for ref, sentinel := range map[string]error{
			"#9": domain.ErrNodeNotFound, "nowhere#1": domain.ErrProjectNotFound, "rival/platform#1": domain.ErrProjectNotFound,
		} {
			_, err := claimNode(ctx, agent, claimNodeReq("req", ref))
			Expect(err).To(MatchError(sentinel), ref)
		}
		var parse *domain.ParseError
		_, err := claimNode(ctx, agent, claimNodeReq("req", ""))
		Expect(errors.As(err, &parse)).To(BeTrue(), "got %v", err)

		bare := claimNodeReq("req", "#1")
		bare.Project = ""
		_, err = claimNode(ctx, agent, bare)
		Expect(err).To(MatchError(domain.ErrNoDefaultProject))
		_, err = claimNode(ctx, agent, claimNodeReq("", "#1"))
		Expect(err).To(MatchError(domain.ErrNoRequestID))
		_, err = claimNode(ctx, domain.Actor{}, claimNodeReq("req", "#1"))
		Expect(err).To(MatchError(domain.ErrNoActor))
		negative := claimNodeReq("req", "#1")
		negative.TTL = -time.Second
		_, err = claimNode(ctx, agent, negative)
		Expect(err).To(MatchError(domain.ErrNegativeDuration))

		By("and a qualified reference needs no project")
		bare.Node = "platform#1"
		_, err = claimNode(ctx, agent, bare)
		Expect(err).NotTo(HaveOccurred())
	})
})
