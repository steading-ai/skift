package domain_test

import (
	"context"
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// complete is a complete_node operation carrying a body and artifacts.
func complete(node, body string, artifacts ...domain.Artifact) domain.Op {
	return domain.Op{CompleteNode: &domain.CompleteNode{Node: node, Result: domain.NodeResult{Body: body, Artifacts: artifacts}}}
}

// textArtifact is an artifact of one inline part.
func textArtifact(name, text string) domain.Artifact {
	return domain.Artifact{Name: name, Parts: []domain.Part{{Text: &domain.TextPart{Text: text, MediaType: "text/markdown"}}}}
}

const specDigest = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// inputs fetches the inputs of a node in a transaction of its own.
func (g *graph) inputs(ctx context.Context, ref string) []domain.Input {
	GinkgoHelper()
	var in []domain.Input
	Expect(g.s.WithTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
		in, err = domain.Inputs(ctx, tx, g.org, g.id(ref))
		return err
	})).To(Succeed())
	return in
}

func (g *graph) results(ctx context.Context, ref string) []store.Result {
	GinkgoHelper()
	rs, err := g.s.Queries().ListResultsForNode(ctx, store.ListResultsForNodeParams{OrgID: g.org, NodeID: g.id(ref)})
	Expect(err).NotTo(HaveOccurred())
	return rs
}

func (g *graph) statuses(ctx context.Context, refs ...string) []string {
	GinkgoHelper()
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, g.getNode(ctx, r).Status)
	}
	return out
}

var _ = Describe("Completion, results, drop, and reopen", Label(testsupport.DBLabel), func() {
	var (
		s     *store.Store
		g     *graph
		actor domain.Actor
	)

	BeforeEach(func(ctx SpecContext) {
		s = store.FromPool(pg.Database(ctx))
		g = newGraph(ctx, s)
		actor = g.principal(ctx)
	})

	Describe("Scenarios", func() {
		It("Downstream context comes from the graph", func(ctx SpecContext) {
			By("given node 3 blocked by nodes 1 and 2, both done with results")
			g.mustApply(ctx, actor, "setup",
				create("one", "One"), create("two", "Two"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "three", Title: "Three", BlockedBy: []string{"one", "two"}}},
			)
			alice, bob := g.agent(ctx), g.agent(ctx)
			first := g.mustClaim(ctx, alice, claimReq("claim-1", time.Minute))
			Expect(first.Node.Number).To(Equal(int64(1)))
			second := g.mustClaim(ctx, bob, claimReq("claim-2", time.Minute))
			Expect(second.Node.Number).To(Equal(int64(2)))
			_, err := g.applyWithLease(ctx, alice, "done-1", first.Lease.ID,
				complete("#1", "# One\n\nShipped the schema.", textArtifact("schema", "CREATE TABLE t ()")))
			Expect(err).NotTo(HaveOccurred())
			_, err = g.applyWithLease(ctx, bob, "done-2", second.Lease.ID,
				complete("#2", "# Two\n\nOpened the PR.", domain.Artifact{
					Name: "pr", Description: "the change", Metadata: map[string]any{"repo": "acme/platform"},
					Parts: []domain.Part{{Reference: &domain.ReferencePart{URI: "git+https://example.com/acme/platform/pull/7?rev=4b825dc642cb6eb9a060e54bf8d69288fbee4904", Digest: specDigest, MediaType: "text/x-diff", Size: 1234}}},
				}))
			Expect(err).NotTo(HaveOccurred())

			By("when I fetch the inputs for node 3")
			in := g.inputs(ctx, "#3")

			By("then both results and their artifacts are returned with their authors")
			Expect(in).To(HaveLen(2))
			Expect(in[0].Node.Number).To(Equal(int64(1)))
			Expect(in[0].Result).NotTo(BeNil())
			Expect(in[0].Result.Body).To(Equal("# One\n\nShipped the schema."))
			Expect(in[0].Result.CompletedBy).To(Equal(alice.PrincipalID))
			Expect(in[0].Artifacts).To(HaveLen(1))
			Expect(in[0].Artifacts[0].Name).To(Equal("schema"))
			Expect(in[0].Artifacts[0].CreatedBy).To(Equal(alice.PrincipalID))
			Expect(in[0].Artifacts[0].Parts).To(HaveLen(1))
			Expect(in[0].Artifacts[0].Parts[0].Kind).To(Equal(domain.PartText))
			Expect(in[0].Artifacts[0].Parts[0].Text).To(HaveValue(Equal("CREATE TABLE t ()")))
			Expect(in[0].Artifacts[0].Parts[0].MediaType).To(HaveValue(Equal("text/markdown")))
			Expect(in[0].Artifacts[0].Parts[0].Size).To(HaveValue(Equal(int64(len("CREATE TABLE t ()")))))

			Expect(in[1].Node.Number).To(Equal(int64(2)))
			Expect(in[1].Result.Body).To(Equal("# Two\n\nOpened the PR."))
			Expect(in[1].Result.CompletedBy).To(Equal(bob.PrincipalID))
			Expect(in[1].Artifacts).To(HaveLen(1))
			Expect(in[1].Artifacts[0].Name).To(Equal("pr"))
			Expect(in[1].Artifacts[0].Description).To(Equal("the change"))
			Expect(in[1].Artifacts[0].CreatedBy).To(Equal(bob.PrincipalID))
			Expect(in[1].Artifacts[0].Metadata).To(MatchJSON(`{"repo": "acme/platform"}`))
			part := in[1].Artifacts[0].Parts[0]
			Expect(part.Kind).To(Equal(domain.PartReference))
			Expect(part.ReferenceUri).To(HaveValue(Equal("git+https://example.com/acme/platform/pull/7?rev=4b825dc642cb6eb9a060e54bf8d69288fbee4904")))
			Expect(part.ReferenceDigest).To(HaveValue(Equal(specDigest)))
			Expect(part.MediaType).To(HaveValue(Equal("text/x-diff")))
			Expect(part.Size).To(HaveValue(Equal(int64(1234))))
		})

		It("A holder cannot complete a node with an unsatisfied blocker", func(ctx SpecContext) {
			By("given an agent holds #1 and files gate #2 blocking it, keeping its lease")
			g.mustApply(ctx, actor, "setup", create("one", "One"))
			agent := g.agent(ctx)
			held := g.mustClaim(ctx, agent, claimReq("claim-1", time.Minute))
			_, err := g.applyWithLease(ctx, agent, "file-gate", held.Lease.ID, rootGate("gate", "Approve it"), addEdge("gate", "#1"))
			Expect(err).NotTo(HaveOccurred())

			By("when it completes #1")
			_, err = g.applyWithLease(ctx, agent, "early", held.Lease.ID, complete("#1", "done anyway"))

			By("then it is refused, naming the gate, and nothing changes")
			Expect(err).To(MatchError(ContainSubstring("blocked by open gate #2")))
			Expect(err).To(MatchError(ContainSubstring("release your lease with reason gate")))
			Expect(err).NotTo(MatchError(ContainSubstring("remove the edge")))
			Expect(g.statuses(ctx, "#1", "#2")).To(Equal([]string{"open", "open"}))
			Expect(g.results(ctx, "#1")).To(BeEmpty())
			Expect(g.getLease(ctx, held.Lease.ID).ReleasedAt).To(BeNil())

			By("and when a user completes the gate, the holder's completion lands")
			g.mustApply(ctx, actor, "approve", complete("#2", "approved"))
			_, err = g.applyWithLease(ctx, agent, "late", held.Lease.ID, complete("#1", "done"))
			Expect(err).NotTo(HaveOccurred())
			Expect(g.statuses(ctx, "#1")).To(Equal([]string{"done"}))
		})

		It("A dropped gate sends nobody off to wait for an answer", func(ctx SpecContext) {
			By("given an agent holds #1, files gate #2 blocking it, and a user drops the gate")
			g.mustApply(ctx, actor, "setup", create("one", "One"))
			agent := g.agent(ctx)
			held := g.mustClaim(ctx, agent, claimReq("claim-1", time.Minute))
			_, err := g.applyWithLease(ctx, agent, "file-gate", held.Lease.ID, rootGate("gate", "Approve it"), addEdge("gate", "#1"))
			Expect(err).NotTo(HaveOccurred())
			g.mustApply(ctx, actor, "drop-gate", drop("#2", domain.DropNoLongerRelevant))

			By("when it completes #1")
			_, err = g.applyWithLease(ctx, agent, "early", held.Lease.ID, complete("#1", "done anyway"))

			By("then it is told to ask a user, in words mill will not read as a lost lease")
			Expect(err).To(MatchError(domain.ErrBlocked))
			Expect(err).To(MatchError(ContainSubstring("blocked by dropped gate #2")))
			Expect(err).To(MatchError(ContainSubstring("ask a user to remove the edge or reopen the gate")))
			for _, mark := range []string{"lease", "fence", "expired", "stale", "reason gate"} {
				Expect(err.Error()).NotTo(ContainSubstring(mark))
			}
		})

		It("An agent holding no lease is not told to undo a gate", func(ctx SpecContext) {
			By("given #2 blocked by open gate #1, and nobody holding it")
			g.mustApply(ctx, actor, "setup",
				rootGate("one", "Approve it"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "two", Title: "Two", BlockedBy: []string{"one"}}},
			)

			By("when an agent completes #2")
			_, err := g.apply(ctx, g.agent(ctx), "early", complete("#2", "done anyway"))

			By("then it is told a user has to act, in words mill will not read as a lost lease")
			Expect(err).To(MatchError(domain.ErrBlocked))
			Expect(err).To(MatchError(ContainSubstring("only a user can complete a gate or remove its edge")))
			Expect(err.Error()).NotTo(ContainSubstring("comment"))
			Expect(err).NotTo(MatchError(ContainSubstring("remove the edge, or complete what blocks it")))
			for _, mark := range []string{"lease", "fence", "expired", "stale", "reason gate"} {
				Expect(err.Error()).NotTo(ContainSubstring(mark))
			}
		})

		It("Nobody completes a node past an unsatisfied edge", func(ctx SpecContext) {
			By("given #2 blocked by open node #1, and #4 by dropped gate #3")
			g.mustApply(ctx, actor, "setup",
				create("one", "One"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "two", Title: "Two", BlockedBy: []string{"one"}}},
				rootGate("three", "Approve it"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "four", Title: "Four", BlockedBy: []string{"three"}}},
				drop("three", domain.DropNoLongerRelevant),
			)

			By("then a user's completion of either is refused")
			_, err := g.apply(ctx, actor, "two-early", complete("#2", "done"))
			Expect(err).To(MatchError(ContainSubstring("blocked by open node #1")))
			Expect(err).To(MatchError(ContainSubstring("remove the edge, or complete what blocks it")))
			_, err = g.apply(ctx, actor, "four-early", complete("#4", "done"))
			Expect(err).To(MatchError(ContainSubstring("blocked by dropped gate #3")))
			Expect(err).To(MatchError(ContainSubstring("nobody will answer a dropped gate, so remove the edge")))
			Expect(err).NotTo(MatchError(ContainSubstring("ask a user")))

			By("and one patch may complete the blocker and then the node it blocked")
			g.mustApply(ctx, actor, "both", complete("#1", "done"), complete("#2", "done"))
			Expect(g.statuses(ctx, "#1", "#2", "#4")).To(Equal([]string{"done", "done", "open"}))

			By("and removing the edge is how a user says the dropped gate no longer matters")
			g.mustApply(ctx, actor, "unlink",
				domain.Op{RemoveEdge: &domain.RemoveEdge{From: "#3", To: "#4"}}, complete("#4", "done"))
			Expect(g.statuses(ctx, "#4")).To(Equal([]string{"done"}))
		})

		It("Completing releases the lease with reason complete", func(ctx SpecContext) {
			By("given an agent holds lease L on node #7")
			g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, 7, nil) })
			agent := g.agent(ctx)
			held := g.mustClaim(ctx, agent, claimReq("claim-7", time.Minute))
			Expect(held.Node.Number).To(Equal(int64(7)))

			By("when it completes #7 carrying L")
			r, err := g.applyWithLease(ctx, agent, "done-7", held.Lease.ID, complete("#7", "the work is done"))
			Expect(err).NotTo(HaveOccurred())

			By("then #7 is done")
			Expect(g.getNode(ctx, "#7").Status).To(Equal("done"))

			By("and L is released with reason complete")
			released := g.getLease(ctx, held.Lease.ID)
			Expect(released.ReleaseReason).To(HaveValue(Equal(domain.ReleaseComplete)))
			Expect(released.ReleasedAt).NotTo(BeNil())

			By("and the release is one event of the transaction that completed the node")
			Expect(ops(r.Events)).To(Equal([]string{domain.OpCompleteNode, domain.OpReleaseLease}))
			Expect(r.Events[1].TxID).To(Equal(r.Events[0].TxID))
			Expect(r.Events[1].Reason).To(HaveValue(Equal(domain.ReleaseComplete)))

			By("and explain on #7 reports no live lease")
			e := g.explain(ctx, "#7")
			Expect(e.Reasons).NotTo(ContainElement(BeReason(domain.ReasonLeased)))
			Expect(e.Reasons).To(HaveExactElements(BeReason(domain.ReasonNotOpen)))
		})

		It("A never-claimed node completes without a lease", func(ctx SpecContext) {
			By("given node #8 has no lease")
			g.given(ctx, func(ctx context.Context, tx store.Tx) { g.node(ctx, tx, 8, nil) })
			Expect(g.explain(ctx, "#8").Reasons).To(BeEmpty())

			By("when a user completes it")
			r, err := g.apply(ctx, actor, "done-8", complete("#8", "done by hand"))
			Expect(err).NotTo(HaveOccurred())

			By("then #8 is done and no lease event is emitted")
			Expect(g.getNode(ctx, "#8").Status).To(Equal("done"))
			Expect(ops(r.Events)).To(Equal([]string{domain.OpCompleteNode}))
		})

		It("Axing functionality takes the subtree", func(ctx SpecContext) {
			By("given node 1 blocks nodes 2 and 3, and node 3 blocks node 4")
			g.mustApply(ctx, actor, "setup",
				create("one", "One"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "two", Title: "Two", BlockedBy: []string{"one"}}},
				domain.Op{CreateNode: &domain.CreateNode{Alias: "three", Title: "Three", BlockedBy: []string{"one"}}},
				domain.Op{CreateNode: &domain.CreateNode{Alias: "four", Title: "Four", BlockedBy: []string{"three"}}},
			)

			By("when node 1 is dropped with cascade")
			r := g.mustApply(ctx, actor, "axe", domain.Op{DropNode: &domain.DropNode{
				Node: "#1", Reason: domain.DropNoLongerRelevant, Cascade: &domain.Cascade{MaxNodes: 4},
			}})

			By("then nodes 1 through 4 are dropped in one transaction")
			Expect(g.statuses(ctx, "#1", "#2", "#3", "#4")).To(Equal([]string{"dropped", "dropped", "dropped", "dropped"}))
			Expect(r.Nodes).To(HaveLen(4))
			Expect(ops(r.Events)).To(Equal([]string{domain.OpDropNode, domain.OpDropNode, domain.OpDropNode, domain.OpDropNode}))
			Expect(ops(g.eventsFor(ctx, "axe"))).To(HaveLen(4), "every drop is recorded under the one request")
			for _, e := range r.Events {
				Expect(e.Reason).To(HaveValue(Equal(domain.DropNoLongerRelevant)))
			}
		})

		It("Reopening does not un-complete descendants", func(ctx SpecContext) {
			By("given node 1 is done and node 2, which it blocked, is also done")
			g.mustApply(ctx, actor, "setup",
				create("one", "One"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "two", Title: "Two", BlockedBy: []string{"one"}}},
				complete("one", "first pass"),
				complete("two", "built on the first pass"),
			)
			Expect(g.statuses(ctx, "#1", "#2")).To(Equal([]string{"done", "done"}))

			By("when node 1 is reopened")
			r := g.mustApply(ctx, actor, "reopen", reopen("#1", "review found a gap"))

			By("then node 2 remains done")
			Expect(g.getNode(ctx, "#1").Status).To(Equal("open"))
			Expect(g.getNode(ctx, "#2").Status).To(Equal("done"))
			Expect(r.Nodes).To(HaveLen(1))
			Expect(ops(r.Events)).To(Equal([]string{domain.OpReopenNode}))
			Expect(g.results(ctx, "#2")).To(HaveLen(1), "node 2 keeps its result")
			Expect(g.nodeEvents(ctx, "#2")).To(HaveLen(3), "create, add_edge, complete, and nothing from the reopen")
		})
	})

	Describe("Completing", func() {
		It("requires a live lease matching the fencing token on a held node", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup", create("a", "A"))
			agentA, agentB := g.agent(ctx), g.agent(ctx)
			first := g.mustClaim(ctx, agentA, claimReq("a-claim", time.Minute))

			By("a completion carrying no lease is rejected")
			_, err := g.apply(ctx, actor, "no-lease", complete("#1", "done"))
			Expect(err).To(MatchError(domain.ErrLeaseRequired))

			By("a completion carrying a reclaimed lease is rejected")
			g.age(ctx, first.Lease.ID, 2*time.Minute, -time.Minute)
			second := g.mustClaim(ctx, agentB, claimReq("b-claim", time.Minute))
			Expect(second.Node.ID).To(Equal(first.Node.ID))
			_, err = g.applyWithLease(ctx, agentA, "stale", first.Lease.ID, complete("#1", "late"))
			Expect(err).To(MatchError(domain.ErrLeaseNotLive))
			Expect(g.getNode(ctx, "#1").Status).To(Equal("open"))
			Expect(g.results(ctx, "#1")).To(BeEmpty())

			By("a completion carrying the node's current lease succeeds")
			r, err := g.applyWithLease(ctx, agentB, "current", second.Lease.ID, complete("#1", "finished"))
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Nodes[0].Status).To(Equal("done"))
			Expect(ops(r.Events)).To(Equal([]string{domain.OpCompleteNode, domain.OpReleaseLease}))
			Expect(g.results(ctx, "#1")).To(HaveLen(1))
			Expect(g.results(ctx, "#1")[0].CompletedBy).To(Equal(agentB.PrincipalID))
		})

		It("denies an agent completing a node it holds no lease on", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup", create("a", "A"))
			_, err := g.apply(ctx, g.agent(ctx), "no-claim", complete("#1", "done"))
			var denial *domain.Denial
			Expect(errors.As(err, &denial)).To(BeTrue(), "expected a policy denial, got %v", err)
			Expect(denial.Op).To(Equal(domain.OpCompleteNode))
			Expect(g.getNode(ctx, "#1").Status).To(Equal("open"))
		})

		It("records the result and artifacts on the event, and satisfies what the node blocked", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup",
				create("a", "A"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "b", Title: "B", BlockedBy: []string{"a"}}},
			)
			Expect(g.explain(ctx, "#2").Ready()).To(BeFalse())

			r := g.mustApply(ctx, actor, "done", complete("#1", "the result", textArtifact("notes", "some notes")))

			Expect(r.Events).To(HaveLen(1))
			Expect(field(r.Events[0].Before, "Status")).To(Equal("open"))
			after := field(r.Events[0].After, "node").(map[string]any)
			Expect(after["Status"]).To(Equal("done"))
			Expect(field(r.Events[0].After, "result").(map[string]any)["Body"]).To(Equal("the result"))
			Expect(field(r.Events[0].After, "artifacts")).To(HaveLen(1))
			Expect(g.explain(ctx, "#2").Ready()).To(BeTrue())
		})

		It("keeps every result across reopen, with the newest current", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup",
				create("a", "A"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "b", Title: "B", BlockedBy: []string{"a"}}},
				complete("a", "first"),
				reopen("a", "not quite"),
				complete("a", "second"),
			)
			Expect(g.results(ctx, "#1")).To(HaveLen(2))
			in := g.inputs(ctx, "#2")
			Expect(in).To(HaveLen(1))
			Expect(in[0].Result.Body).To(Equal("second"))
		})

		It("rejects a done or dropped node, a missing body, and a body over the cap before writing", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup", create("a", "A"), create("b", "B"), drop("b", domain.DropSuperseded))

			_, err := g.apply(ctx, actor, "empty", complete("#1", ""))
			Expect(err).To(MatchError(domain.ErrResultRequired))
			var opErr *domain.OpError
			Expect(errors.As(err, &opErr)).To(BeTrue(), "expected an operation error, got %v", err)
			Expect(opErr.Op).To(Equal(domain.OpCompleteNode))
			Expect(g.countEvents(ctx, "empty")).To(BeZero())

			_, err = g.apply(ctx, actor, "huge", complete("#1", strings.Repeat("x", domain.MaxResultBytes+1)))
			var limitErr *domain.LimitError
			Expect(errors.As(err, &limitErr)).To(BeTrue(), "expected a limit error, got %v", err)
			Expect(limitErr.Limit).To(Equal(domain.LimitResultBytes))

			_, err = g.apply(ctx, actor, "dropped", complete("#2", "done"))
			Expect(err).To(MatchError(ContainSubstring("is dropped")))

			g.mustApply(ctx, actor, "done", complete("#1", "done"))
			_, err = g.apply(ctx, actor, "again", complete("#1", "done twice"))
			Expect(err).To(MatchError(ContainSubstring("is done")))
			Expect(g.results(ctx, "#1")).To(HaveLen(1))
		})

		It("rejects malformed artifacts before writing", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup", create("a", "A"))
			reject := func(requestID string, art domain.Artifact, want string) {
				GinkgoHelper()
				_, err := g.apply(ctx, actor, requestID, complete("#1", "done", art))
				Expect(err).To(MatchError(ContainSubstring(want)))
			}
			text := &domain.TextPart{Text: "t"}
			reject("unnamed", domain.Artifact{Parts: []domain.Part{{Text: text}}}, "a name is required")
			reject("partless", domain.Artifact{Name: "x"}, "at least one part")
			reject("empty-part", domain.Artifact{Name: "x", Parts: []domain.Part{{}}}, "exactly one of")
			reject("two-kinds", domain.Artifact{Name: "x", Parts: []domain.Part{{Text: text, Blob: &domain.BlobPart{Digest: specDigest}}}}, "exactly one of")
			reject("bad-digest", domain.Artifact{Name: "x", Parts: []domain.Part{{Reference: &domain.ReferencePart{URI: "https://x", Digest: "md5:abc"}}}}, "not sha256")
			reject("no-uri", domain.Artifact{Name: "x", Parts: []domain.Part{{Reference: &domain.ReferencePart{Digest: specDigest}}}}, "needs a uri")
			reject("big", domain.Artifact{Name: "x", Parts: []domain.Part{{Text: &domain.TextPart{Text: strings.Repeat("x", domain.MaxInlinePartBytes+1)}}}}, string(domain.LimitInlinePartBytes))

			_, err := g.apply(ctx, actor, "twice", complete("#1", "done", textArtifact("x", "1"), textArtifact("x", "2")))
			Expect(err).To(MatchError(ContainSubstring("named twice")))

			_, err = g.apply(ctx, actor, "no-blob", complete("#1", "done", domain.Artifact{Name: "x", Parts: []domain.Part{{Blob: &domain.BlobPart{Digest: specDigest}}}}))
			Expect(err).To(MatchError(domain.ErrBlobNotFound))
			Expect(g.getNode(ctx, "#1").Status).To(Equal("open"))
			Expect(g.results(ctx, "#1")).To(BeEmpty())
		})

		It("attaches a managed blob the organization holds, with its media type and size", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup", create("a", "A"))
			g.given(ctx, func(ctx context.Context, tx store.Tx) {
				_, err := tx.CreateBlob(ctx, store.CreateBlobParams{OrgID: g.org, Digest: specDigest, MediaType: "application/zip", Size: 99, Backend: "fs"})
				Expect(err).NotTo(HaveOccurred())
			})
			g.mustApply(ctx, actor, "done", complete("#1", "done", domain.Artifact{Name: "bundle", Parts: []domain.Part{{Blob: &domain.BlobPart{Digest: specDigest}}}}))
			g.mustApply(ctx, actor, "next", domain.Op{CreateNode: &domain.CreateNode{Alias: "b", Title: "B", BlockedBy: []string{"#1"}}})

			in := g.inputs(ctx, "#2")
			part := in[0].Artifacts[0].Parts[0]
			Expect(part.Kind).To(Equal(domain.PartBlob))
			Expect(part.BlobDigest).To(HaveValue(Equal(specDigest)))
			Expect(part.MediaType).To(HaveValue(Equal("application/zip")))
			Expect(part.Size).To(HaveValue(Equal(int64(99))))
		})
	})

	Describe("Dropping", func() {
		It("without cascade leaves dependents open and unblocked", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup",
				create("one", "One"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "two", Title: "Two", BlockedBy: []string{"one"}}},
				domain.Op{CreateNode: &domain.CreateNode{Alias: "three", Title: "Three", BlockedBy: []string{"two"}}},
			)
			Expect(g.explain(ctx, "#2").Ready()).To(BeFalse())

			r := g.mustApply(ctx, actor, "drop", drop("#1", domain.DropNotViable))

			Expect(g.statuses(ctx, "#1", "#2", "#3")).To(Equal([]string{"dropped", "open", "open"}))
			Expect(r.Nodes).To(HaveLen(1))
			Expect(g.explain(ctx, "#2").Ready()).To(BeTrue())
			Expect(g.explain(ctx, "#3").Ready()).To(BeFalse(), "node 3 still waits on node 2")
		})

		It("with cascade rolls the whole subtree back when one node in it cannot be dropped", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup",
				create("one", "One"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "two", Title: "Two", BlockedBy: []string{"one"}}},
				domain.Op{CreateNode: &domain.CreateNode{Alias: "three", Title: "Three", Priority: "p0"}},
			)
			agent := g.agent(ctx)
			holder := g.mustClaim(ctx, agent, claimReq("claim", time.Minute))
			Expect(holder.Node.Number).To(Equal(int64(3)))
			_, err := g.applyWithLease(ctx, agent, "link", holder.Lease.ID, addEdge("#2", "#3"))
			Expect(err).NotTo(HaveOccurred())

			_, err = g.apply(ctx, actor, "axe", domain.Op{DropNode: &domain.DropNode{Node: "#1", Reason: domain.DropSuperseded, Cascade: &domain.Cascade{MaxNodes: 3}}})

			Expect(err).To(MatchError(domain.ErrLeaseRequired), "node 3 is held, and the patch carries no lease")
			Expect(g.statuses(ctx, "#1", "#2", "#3")).To(Equal([]string{"open", "open", "open"}))
			Expect(g.countEvents(ctx, "axe")).To(BeZero())
		})
	})

	Describe("Inputs", func() {
		It("returns a predecessor that has not completed with no result", func(ctx SpecContext) {
			g.mustApply(ctx, actor, "setup",
				create("open", "Open"), create("dropped", "Dropped"),
				domain.Op{CreateNode: &domain.CreateNode{Alias: "c", Title: "C", BlockedBy: []string{"open", "dropped"}}},
				create("unrelated", "Unrelated"),
				drop("dropped", domain.DropSuperseded),
			)
			in := g.inputs(ctx, "#3")
			Expect(in).To(HaveLen(2))
			Expect(in[0].Node.Status).To(Equal("open"))
			Expect(in[0].Result).To(BeNil())
			Expect(in[1].Node.Status).To(Equal("dropped"))
			Expect(in[1].Result).To(BeNil())
			Expect(in[1].Artifacts).To(BeEmpty())
		})

		It("reports an unknown node", func(ctx SpecContext) {
			err := s.WithTx(ctx, func(ctx context.Context, tx store.Tx) error {
				_, err := domain.Inputs(ctx, tx, g.org, domain.NewULID())
				return err
			})
			Expect(err).To(MatchError(domain.ErrNodeNotFound))
		})
	})
})
