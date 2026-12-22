package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/server"
	"github.com/steading-ai/skift/internal/server/interceptor"
	"github.com/steading-ai/skift/internal/testsupport"
)

var _ = Describe("GraphService", Label(testsupport.DBLabel), func() {
	var f *fixture

	BeforeEach(func(ctx SpecContext) {
		f = newFixture(ctx)
	})

	Describe("entries", func() {
		setEntry := func(namespace, key string, value any) *skiftv1.PatchOp {
			GinkgoHelper()
			v, err := structpb.NewValue(value)
			Expect(err).NotTo(HaveOccurred())
			return &skiftv1.PatchOp{Op: &skiftv1.PatchOp_SetEntry{SetEntry: &skiftv1.SetEntryOp{Node: "#1", Namespace: namespace, Key: key, Value: v}}}
		}
		list := func(ctx SpecContext, req *skiftv1.ListEntriesRequest) *skiftv1.ListEntriesResponse {
			GinkgoHelper()
			res, err := f.graph().ListEntries(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			return res
		}
		keys := func(entries []*skiftv1.Entry) []string {
			out := []string{}
			for _, e := range entries {
				out = append(out, e.GetNamespace()+" "+e.GetKey())
			}
			return out
		}

		BeforeEach(func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Feedback"))
		})

		It("carries a node's counts in the summary and full views, and not in refs", func(ctx SpecContext) {
			res := f.mustApply(ctx, setEntry("stead.ing/votes", "s1", true), setEntry("stead.ing/votes", "s2", true), setEntry("stead.ing/plan", "due", "2027-03-01"))
			Expect(res.GetEventCount()).To(BeEquivalentTo(3))

			want := []*skiftv1.EntryCount{{Namespace: "stead.ing/plan", Entries: 1}, {Namespace: "stead.ing/votes", Entries: 2}}
			for _, view := range []skiftv1.View{skiftv1.View_VIEW_SUMMARY, skiftv1.View_VIEW_FULL} {
				got, err := f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{Project: "platform", Node: "#1", View: view})
				Expect(err).NotTo(HaveOccurred())
				Expect(got.GetNode().GetEntryCounts()).To(HaveExactElements(want[0], want[1]), view.String())
			}
			refs, err := f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{Project: "platform", Node: "#1", View: skiftv1.View_VIEW_REFS})
			Expect(err).NotTo(HaveOccurred())
			Expect(refs.GetNode().GetEntryCounts()).To(BeEmpty())

			listed, err := f.graph().ListNodes(ctx, &skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Projects: []string{"platform"}}})
			Expect(err).NotTo(HaveOccurred())
			Expect(listed.GetNodes()[0].GetEntryCounts()).To(HaveLen(2), "and so does every read of summaries")

			By("and a vote cast again changes nothing")
			Expect(f.mustApply(ctx, setEntry("stead.ing/votes", "s1", true)).GetEventCount()).To(BeZero())
		})

		It("pages a node's entries by the page size asked, of one namespace when asked, values intact", func(ctx SpecContext) {
			f.mustApply(ctx,
				setEntry("stead.ing/plan", "due", "2027-03-01"),
				setEntry("stead.ing/plan", "estimate", map[string]any{"days": 3}),
				setEntry("stead.ing/votes", "s1", true),
			)

			first := list(ctx, &skiftv1.ListEntriesRequest{Project: "platform", Node: "#1", PageSize: 2})
			Expect(keys(first.GetEntries())).To(Equal([]string{"stead.ing/plan due", "stead.ing/plan estimate"}))
			Expect(first.GetEntries()[1].GetValue().AsInterface()).To(Equal(map[string]any{"days": float64(3)}))
			Expect(first.GetEntries()[0].GetWrittenBy()).To(Equal(f.user.ID))
			Expect(first.GetNextPageToken()).NotTo(BeEmpty())

			second := list(ctx, &skiftv1.ListEntriesRequest{Project: "platform", Node: "#1", PageSize: 2, PageToken: first.GetNextPageToken()})
			Expect(keys(second.GetEntries())).To(Equal([]string{"stead.ing/votes s1"}))
			Expect(second.GetNextPageToken()).To(BeEmpty())

			votes := list(ctx, &skiftv1.ListEntriesRequest{Node: "platform#1", Namespace: "stead.ing/votes"})
			Expect(keys(votes.GetEntries())).To(Equal([]string{"stead.ing/votes s1"}))

			_, err := f.graph().ListEntries(ctx, &skiftv1.ListEntriesRequest{Project: "platform", Node: "#1", PageToken: "not-a-token"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})

		It("refuses an entry with no value, a malformed namespace and an absent removal by their codes", func(ctx SpecContext) {
			_, err := f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_SetEntry{SetEntry: &skiftv1.SetEntryOp{Node: "#1", Namespace: "stead.ing/votes", Key: "s1"}}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			_, err = f.apply(ctx, "platform", setEntry("votes", "s1", true))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_RemoveEntry{RemoveEntry: &skiftv1.RemoveEntryOp{Node: "#1", Namespace: "stead.ing/votes", Key: "s1"}}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		})
	})

	Describe("ApplyPatch", func() {
		It("A rejected patch reports why", func(ctx SpecContext) {
			By("given a patch forming a cycle")
			project := f.project(ctx, "Platform")
			patch := []*skiftv1.PatchOp{
				createOp("a", "First"), createOp("b", "Second"),
				edgeOp("a", "b"), edgeOp("b", "a"),
			}

			By("when it is applied over the wire")
			_, err := f.apply(ctx, project.GetSlug(), patch...)

			By("then the response is a failed precondition naming the cycle path")
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err.Error()).To(SatisfyAll(
				ContainSubstring("cycle"),
				ContainSubstring("platform#1"),
				ContainSubstring("platform#2"),
			))

			By("and nothing of the patch was kept")
			_, err = f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{Project: "platform", Node: "#1"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		})

		It("A stale lease is reported distinctly", func(ctx SpecContext) {
			By("given a write with an expired lease id")
			project := f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Work"))
			claimed := f.claim(ctx, project.GetSlug(), durationpb.New(time.Millisecond))
			Expect(claimed.GetLease().GetId()).NotTo(BeEmpty())
			time.Sleep(50 * time.Millisecond)

			f.as(f.agent)
			_, stale := f.applyWith(ctx, &skiftv1.ApplyPatchRequest{
				RequestId: newID(), Project: "platform", LeaseId: claimed.GetLease().GetId(),
				Ops: []*skiftv1.PatchOp{updateOp(&skiftv1.UpdateNodeOp{Node: "#1", Title: ptr("Renamed")})},
			})

			By("and a write the policy refuses, for comparison")
			_, denied := f.apply(ctx, "platform", createOpWith(&skiftv1.CreateNodeOp{
				Alias: "x", Parent: "#1", Title: "An agent may not file under another principal's node without a lease",
			}))

			By("then the response code distinguishes it from a permission denial")
			Expect(connect.CodeOf(stale)).To(Equal(connect.CodeFailedPrecondition))
			Expect(stale.Error()).To(ContainSubstring("lease is not live"))
			Expect(connect.CodeOf(denied)).To(Equal(connect.CodePermissionDenied))
			Expect(connect.CodeOf(stale)).NotTo(Equal(connect.CodeOf(denied)))
		})

		It("Output-only fields set by a client are ignored, never honored", func(ctx SpecContext) {
			By("given an artifact whose text part claims a digest and size the server did not compute")
			f.project(ctx, "Platform")
			forged := &skiftv1.Artifact{Name: "notes", Parts: []*skiftv1.Part{{Content: &skiftv1.Part_Text{Text: &skiftv1.TextPart{
				Text: "hello", Digest: "sha256:forged", Size: 999,
			}}}}}

			By("when it is attached over the wire")
			f.mustApply(ctx, createOp("a", "Work"), attachOp("a", forged))

			By("then the stored part carries the server's digest and size")
			sum := sha256.Sum256([]byte("hello"))
			part := f.getNode(ctx, "platform", "#1").GetArtifacts()[0].GetParts()[0].GetText()
			Expect(part.GetDigest()).To(Equal("sha256:" + hex.EncodeToString(sum[:])))
			Expect(part.GetSize()).To(BeEquivalentTo(5))
		})

		It("returns the nodes, aliases, and events a patch produced, attributed to the caller", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			res, err := f.applyWith(ctx, &skiftv1.ApplyPatchRequest{RequestId: newID(), Project: "platform", View: skiftv1.View_VIEW_FULL, Ops: []*skiftv1.PatchOp{
				createOp("root", "Root"),
				createOpWith(&skiftv1.CreateNodeOp{Alias: "child", Title: "Child", Parent: "root", Priority: skiftv1.Priority_PRIORITY_P0, Labels: []string{"infra"}}),
			}})
			Expect(err).NotTo(HaveOccurred())

			Expect(res.GetAliases()).To(Equal(map[string]string{"root": "platform#1", "child": "platform#2"}))
			Expect(numbers(res.GetNodes())).To(Equal([]int64{1, 2}))
			root, child := res.GetNodes()[0], res.GetNodes()[1]
			Expect(root.GetStatus()).To(Equal(skiftv1.Status_STATUS_OPEN))
			Expect(root.GetPriority()).To(Equal(skiftv1.Priority_PRIORITY_P2), "the default priority")
			Expect(root.GetReady()).To(BeFalse(), "an open child keeps the parent from being ready")
			Expect(root.GetHumanTouched()).To(BeTrue(), "a user created it")
			Expect(child.GetParentId()).To(Equal(root.GetId()))
			Expect(child.GetPriority()).To(Equal(skiftv1.Priority_PRIORITY_P0))
			Expect(child.GetLabels()).To(Equal([]string{"infra"}))
			Expect(child.GetReady()).To(BeTrue())
			Expect(child.GetContextId()).NotTo(BeEmpty())
			Expect(child.GetReference()).To(Equal("platform#2"))

			Expect(res.GetEvents()).To(HaveLen(2))
			Expect(res.GetEventCount()).To(BeEquivalentTo(2))
			ev := res.GetEvents()[0]
			Expect(ev.GetOp()).To(Equal("create_node"))
			Expect(ev.GetPrincipal()).To(Equal(f.user.ID))
			Expect(ev.GetPrincipalKind()).To(Equal(skiftv1.PrincipalKind_PRINCIPAL_KIND_USER))
			Expect(ev.GetIdentityScheme()).To(Equal(interceptor.SchemeUnix))
			Expect(ev.GetAfter().GetFields()).To(HaveKey("Title"))
			Expect(ev.GetBefore()).To(BeNil())
		})

		It("replays a repeated request id and refuses the same id with different content", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			req := &skiftv1.ApplyPatchRequest{RequestId: newID(), Project: "platform", Ops: []*skiftv1.PatchOp{createOp("a", "Once")}}
			first, err := f.applyWith(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			again, err := f.applyWith(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.GetNodes()[0].GetId()).To(Equal(first.GetNodes()[0].GetId()))

			req.Ops = []*skiftv1.PatchOp{createOp("a", "Different")}
			_, err = f.applyWith(ctx, req)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeAlreadyExists))
		})

		It("rejects a patch over a ceiling as resource exhausted and a malformed one as invalid", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			_, err := f.apply(ctx, "platform", createOpWith(&skiftv1.CreateNodeOp{Title: "Big", Body: string(make([]byte, 257<<10))}))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeResourceExhausted))

			_, err = f.applyWith(ctx, &skiftv1.ApplyPatchRequest{Project: "platform", Ops: []*skiftv1.PatchOp{createOp("a", "No request id")}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))

			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_DropNode{DropNode: &skiftv1.DropNodeOp{Node: "#1"}}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a drop needs a reason")

			_, err = f.apply(ctx, "nowhere", createOp("a", "Lost"))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		})
	})

	Describe("views", func() {
		// bigPatch is a patch of one create_node per alias, each with a
		// body of size bytes.
		bigPatch := func(aliases []string, size int) []*skiftv1.PatchOp {
			ops := make([]*skiftv1.PatchOp, 0, len(aliases))
			for _, alias := range aliases {
				ops = append(ops, createOpWith(&skiftv1.CreateNodeOp{Alias: alias, Title: "Node " + alias, Body: strings.Repeat(alias[:1], size)}))
			}
			return ops
		}

		Describe("Scenario: A write does not echo what it was sent", func() {
			It("A write does not echo what it was sent", func(ctx SpecContext) {
				By("given a patch of one create_node with a 3000-byte body")
				f.project(ctx, "Platform")
				patch := bigPatch([]string{"big"}, 3000)

				By("when it is applied with no view")
				res := f.mustApply(ctx, patch...)

				By("then the response maps the alias to a reference")
				Expect(res.GetAliases()).To(Equal(map[string]string{"big": "platform#1"}))
				Expect(res.GetNodes()).To(HaveLen(1))
				Expect(res.GetNodes()[0].GetReference()).To(Equal("platform#1"))
				Expect(res.GetNodes()[0].GetNumber()).To(BeEquivalentTo(1))
				Expect(res.GetNodes()[0].GetReady()).To(BeTrue())

				By("and the response contains no body and no events")
				Expect(res.GetNodes()[0].GetBody()).To(BeEmpty())
				Expect(res.GetEvents()).To(BeEmpty())
				wire := wireJSON(res)
				Expect(wire).NotTo(ContainSubstring(`"body"`))
				Expect(wire).NotTo(ContainSubstring(`"events"`))
				Expect(wire).NotTo(ContainSubstring(`"title"`), "refs is not a summary")

				By("and the response carries event_count 1")
				Expect(res.GetEventCount()).To(BeEquivalentTo(1))
				Expect(res.GetRequestId()).To(HaveLen(26))
			})
		})

		Describe("Scenario: Full is available on request", func() {
			It("Full is available on request", func(ctx SpecContext) {
				By("given the same patch")
				f.project(ctx, "Platform")
				patch := bigPatch([]string{"big"}, 3000)

				By("when it is applied with view full")
				res, err := f.applyWith(ctx, &skiftv1.ApplyPatchRequest{RequestId: newID(), Project: "platform", Ops: patch, View: skiftv1.View_VIEW_FULL})
				Expect(err).NotTo(HaveOccurred())

				By("then the response contains the events and the node bodies")
				Expect(res.GetEvents()).To(HaveLen(1))
				Expect(res.GetEvents()[0].GetOp()).To(Equal("create_node"))
				Expect(res.GetNodes()).To(HaveLen(1))
				Expect(res.GetNodes()[0].GetBody()).To(Equal(strings.Repeat("b", 3000)))
				Expect(res.GetNodes()[0].GetTitle()).To(Equal("Node big"))
				Expect(res.GetEventCount()).To(BeEquivalentTo(1))
			})
		})

		It("keeps a 28-operation patch of 2 KB bodies under 4 KB on the wire", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			aliases := make([]string, 0, 28)
			for i := range 28 {
				aliases = append(aliases, fmt.Sprintf("n%d", i+1))
			}
			res := f.mustApply(ctx, bigPatch(aliases, 2048)...)

			Expect(res.GetNodes()).To(HaveLen(28))
			Expect(res.GetAliases()).To(HaveLen(28))
			Expect(res.GetEventCount()).To(BeEquivalentTo(28))
			wire := wireJSON(res)
			Expect(wire).NotTo(ContainSubstring(`"body"`))
			Expect(wire).NotTo(ContainSubstring(`"events"`))
			Expect(len(wire)).To(BeNumerically("<", 4096), "the response was %d bytes", len(wire))
		})

		It("projects a summary as the fields that choose work, and never the body", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOpWith(&skiftv1.CreateNodeOp{Alias: "a", Title: "Choose me", Kind: "bug", Body: "the body", Priority: skiftv1.Priority_PRIORITY_P1, Labels: []string{"infra"}}))

			list, err := f.graph().ListNodes(ctx, &skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Projects: []string{"platform"}}})
			Expect(err).NotTo(HaveOccurred())
			n := list.GetNodes()[0]
			Expect(n.GetTitle()).To(Equal("Choose me"))
			Expect(n.GetKind()).To(Equal("bug"))
			Expect(n.GetPriority()).To(Equal(skiftv1.Priority_PRIORITY_P1))
			Expect(n.GetStatus()).To(Equal(skiftv1.Status_STATUS_OPEN))
			Expect(n.GetLabels()).To(Equal([]string{"infra"}))
			Expect(n.GetReference()).To(Equal("platform#1"))
			Expect(n.GetReady()).To(BeTrue())
			Expect(wireJSON(list)).NotTo(ContainSubstring(`"body"`))

			hits, err := f.graph().Search(ctx, &skiftv1.SearchRequest{Query: "choose"})
			Expect(err).NotTo(HaveOccurred())
			Expect(hits.GetHits()).To(HaveLen(1))
			Expect(hits.GetHits()[0].GetNode().GetReference()).To(Equal("platform#1"))
			Expect(hits.GetHits()[0].GetNode().GetTitle()).To(Equal("Choose me"))
			Expect(wireJSON(hits)).NotTo(ContainSubstring(`"body"`))

			full, err := f.graph().Search(ctx, &skiftv1.SearchRequest{Query: "choose", View: skiftv1.View_VIEW_FULL})
			Expect(err).NotTo(HaveOccurred())
			Expect(full.GetHits()[0].GetNode().GetBody()).To(Equal("the body"))
		})
	})

	Describe("GetNode", func() {
		It("returns the body with no view, and leaves content out of a narrower one", func(ctx SpecContext) {
			project := f.project(ctx, "Platform")
			f.mustApply(ctx, createOpWith(&skiftv1.CreateNodeOp{Alias: "a", Title: "Read me", Body: "the prompt"}), commentOp("a", "a note"))

			shown := f.getNode(ctx, "platform", "#1")
			Expect(shown.GetNode().GetBody()).To(Equal("the prompt"))
			Expect(shown.GetNode().GetReference()).To(Equal("platform#1"))
			Expect(shown.GetComments()).To(HaveLen(1))

			res, err := f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{Project: "platform", Node: "#1", View: skiftv1.View_VIEW_SUMMARY})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetNode().GetTitle()).To(Equal("Read me"))
			Expect(res.GetNode().GetProjectId()).To(Equal(project.GetId()), "a summary says which project the node is in; search crosses them")
			Expect(res.GetNode().GetBody()).To(BeEmpty())
			Expect(res.GetComments()).To(BeEmpty())
		})

		It("returns a node with its edges, result, artifacts, comments, and lease", func(ctx SpecContext) {
			project := f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "First"), createOp("b", "Second"), edgeOp("a", "b"), commentOp("b", "Looks right"))
			f.mustApply(ctx, completeOp("#1", "Done, see the notes", textArtifact("notes", "the notes")))

			second := f.getNode(ctx, "platform", "#2")
			Expect(second.GetNode().GetTitle()).To(Equal("Second"))
			Expect(second.GetEdges()).To(HaveLen(1))
			Expect(second.GetEdges()[0].GetKind()).To(Equal(skiftv1.EdgeKind_EDGE_KIND_BLOCKS))
			Expect(second.GetComments()).To(HaveLen(1))
			Expect(second.GetComments()[0].GetBody()).To(Equal("Looks right"))
			Expect(second.GetComments()[0].GetAuthor()).To(Equal(f.user.ID))
			Expect(second.GetNode().GetReady()).To(BeTrue(), "its blocker is done")

			first := f.getNode(ctx, "", "platform#1")
			Expect(first.GetNode().GetStatus()).To(Equal(skiftv1.Status_STATUS_DONE))
			Expect(first.GetResult().GetBody()).To(Equal("Done, see the notes"))
			Expect(first.GetResult().GetArtifacts()).To(HaveLen(1))
			Expect(first.GetArtifacts()[0].GetName()).To(Equal("notes"))
			Expect(first.GetLease()).To(BeNil())

			claimed := f.claim(ctx, project.GetSlug(), nil)
			Expect(claimed.GetNode().GetNumber()).To(BeEquivalentTo(2))
			held := f.getNode(ctx, "platform", "#2")
			Expect(held.GetLease().GetId()).To(Equal(claimed.GetLease().GetId()))
			Expect(held.GetLease().GetHolder()).To(Equal(f.agent.ID))
			Expect(held.GetNode().GetClaimed()).To(BeTrue())
		})

		It("reports a missing node as not found and an unresolvable reference as invalid", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			_, err := f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{Project: "platform", Node: "#9"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			_, err = f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{Node: "#1"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a bare number needs a project")
		})
	})

	Describe("GetInputs", func() {
		// handoff builds A and B done with results, D open, E dropped,
		// all four blocking C, and returns C's reference.
		handoff := func(ctx SpecContext) string {
			GinkgoHelper()
			f.project(ctx, "Platform")
			f.mustApply(ctx,
				createOp("a", "Alpha"), createOp("b", "Beta"), createOp("d", "Delta"), createOp("e", "Epsilon"),
				createOpWith(&skiftv1.CreateNodeOp{Alias: "c", Title: "Gamma", BlockedBy: []string{"a", "b", "d", "e"}}),
			)
			f.mustApply(ctx, completeOp("#1", "alpha"), completeOp("#2", "beta"))
			f.mustApply(ctx, &skiftv1.PatchOp{Op: &skiftv1.PatchOp_DropNode{DropNode: &skiftv1.DropNodeOp{
				Node: "#4", Reason: skiftv1.DropReason_DROP_REASON_NO_LONGER_RELEVANT,
			}}})
			return "#5"
		}

		Describe("Scenario: A downstream agent reads what it depends on", func() {
			It("A downstream agent reads what it depends on", func(ctx SpecContext) {
				By("given nodes A and B are done with results, and both block C")
				f.project(ctx, "Platform")
				f.mustApply(ctx,
					createOp("a", "Alpha"), createOp("b", "Beta"),
					createOpWith(&skiftv1.CreateNodeOp{Alias: "c", Title: "Gamma", BlockedBy: []string{"a", "b"}}),
				)
				f.mustApply(ctx, completeOp("#1", "alpha"), completeOp("#2", "beta"))

				By("when an agent claims C and calls inputs on it")
				claimed := f.claim(ctx, "platform", nil)
				Expect(claimed.GetNode().GetReference()).To(Equal("platform#3"))
				f.as(f.agent)
				defer f.as(f.user)
				res, err := f.graph().GetInputs(ctx, &skiftv1.GetInputsRequest{Project: "platform", Node: "#3"})
				Expect(err).NotTo(HaveOccurred())

				By("then it receives both results with the references they came from")
				Expect(res.GetInputs()).To(HaveLen(2))
				Expect(res.GetInputs()[0].GetNode().GetReference()).To(Equal("platform#1"))
				Expect(res.GetInputs()[0].GetResult().GetBody()).To(Equal("alpha"))
				Expect(res.GetInputs()[1].GetNode().GetReference()).To(Equal("platform#2"))
				Expect(res.GetInputs()[1].GetResult().GetBody()).To(Equal("beta"))

				By("and the claim that handed C over said the inputs were there")
				Expect(claimed.GetInputs().GetCount()).To(Equal(int32(2)))
				Expect(claimed.GetInputs().GetBytes()).To(Equal(int64(len("alpha") + len("beta"))))
			})
		})

		Describe("Scenario: The hint is cheap and the body is on request", func() {
			It("The hint is cheap and the body is on request", func(ctx SpecContext) {
				By("given the same graph")
				f.project(ctx, "Platform")
				f.mustApply(ctx,
					createOp("a", "Alpha"), createOp("b", "Beta"),
					createOpWith(&skiftv1.CreateNodeOp{Alias: "c", Title: "Gamma", BlockedBy: []string{"a", "b"}}),
				)
				f.mustApply(ctx, completeOp("#1", "alpha"), completeOp("#2", "beta"))

				By("when the agent calls show_node on C")
				shown := f.getNode(ctx, "platform", "#3")

				By("then the response says two inputs totalling N bytes")
				Expect(shown.GetInputs().GetCount()).To(Equal(int32(2)))
				Expect(shown.GetInputs().GetBytes()).To(Equal(int64(len("alpha") + len("beta"))))

				By("and the response does not contain either result body")
				raw, err := protojson.Marshal(shown)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(raw)).NotTo(ContainSubstring("alpha"))
				Expect(string(raw)).NotTo(ContainSubstring("beta"))
			})
		})

		Describe("Scenario: A claimant learns someone left a note", func() {
			It("A claimant learns someone left a note", func(ctx SpecContext) {
				By("given a person commented on a ready node")
				f.project(ctx, "Platform")
				f.mustApply(ctx, createOp("a", "Alpha"))
				f.mustApply(ctx, commentOp("#1", "use the staging bucket, not prod"))

				By("when an agent claims it")
				claimed := f.claim(ctx, "platform", nil)
				Expect(claimed.GetNode().GetReference()).To(Equal("platform#1"))

				By("then the claim says one unresolved comment is there, and when it was written")
				Expect(claimed.GetComments().GetUnresolved()).To(Equal(int32(1)))
				Expect(claimed.GetComments().GetLatestAt().AsTime()).To(BeTemporally("~", time.Now(), time.Minute))

				By("and the claim does not contain the comment body")
				raw, err := protojson.Marshal(claimed)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(raw)).NotTo(ContainSubstring("staging bucket"))
			})
		})

		Describe("Scenario: The comments hint survives a narrow view", func() {
			It("The comments hint survives a narrow view", func(ctx SpecContext) {
				By("given a node with a comment")
				f.project(ctx, "Platform")
				f.mustApply(ctx, createOp("a", "Alpha"))
				f.mustApply(ctx, commentOp("#1", "use the staging bucket, not prod"))

				By("when show_node is called with the summary view")
				res, err := f.graph().GetNode(ctx, &skiftv1.GetNodeRequest{
					Project: "platform", Node: "#1", View: skiftv1.View_VIEW_SUMMARY,
				})
				Expect(err).NotTo(HaveOccurred())

				By("then the response counts the comment")
				Expect(res.GetCommentsHint().GetUnresolved()).To(Equal(int32(1)))
				Expect(res.GetCommentsHint().GetLatestAt()).NotTo(BeNil())

				By("and does not contain its body")
				Expect(res.GetComments()).To(BeEmpty())
				raw, err := protojson.Marshal(res)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(raw)).NotTo(ContainSubstring("staging bucket"))
			})
		})

		Describe("Scenario: Resolving clears the comments hint", func() {
			It("Resolving clears the comments hint", func(ctx SpecContext) {
				By("given a claimed node whose only comment is then resolved")
				f.project(ctx, "Platform")
				f.mustApply(ctx, createOp("a", "Alpha"))
				f.mustApply(ctx, commentOp("#1", "use the staging bucket, not prod"))
				claimed := f.claim(ctx, "platform", nil)
				Expect(claimed.GetComments().GetUnresolved()).To(Equal(int32(1)))
				id := f.getNode(ctx, "platform", "#1").GetComments()[0].GetId()
				f.mustApply(ctx, &skiftv1.PatchOp{Op: &skiftv1.PatchOp_ResolveComment{ResolveComment: &skiftv1.ResolveCommentOp{CommentId: id}}})
				f.as(f.agent)
				_, err := f.work().Release(ctx, &skiftv1.ReleaseRequest{
					RequestId: newID(), LeaseId: claimed.GetLease().GetId(), Reason: skiftv1.ReleaseReason_RELEASE_REASON_PREEMPTED,
				})
				f.as(f.user)
				Expect(err).NotTo(HaveOccurred())

				By("when the node is claimed again")
				again := f.claim(ctx, "platform", nil)
				Expect(again.GetNode().GetReference()).To(Equal("platform#1"))

				By("then the hint reports no unresolved comments and no date")
				Expect(again.GetComments().GetUnresolved()).To(BeZero())
				Expect(again.GetComments().GetLatestAt()).To(BeNil())
			})
		})

		Describe("Scenario: Only satisfied predecessors are inputs", func() {
			It("Only satisfied predecessors are inputs", func(ctx SpecContext) {
				By("given D blocks C and D is still open")
				node := handoff(ctx)
				Expect(f.getNode(ctx, "platform", "#3").GetNode().GetStatus()).To(Equal(skiftv1.Status_STATUS_OPEN))

				By("when inputs is called on C")
				res, err := f.graph().GetInputs(ctx, &skiftv1.GetInputsRequest{Project: "platform", Node: node})
				Expect(err).NotTo(HaveOccurred())

				By("then D is not in the response")
				refs := make([]string, 0, len(res.GetInputs()))
				for _, in := range res.GetInputs() {
					refs = append(refs, in.GetNode().GetReference())
				}
				Expect(refs).NotTo(ContainElement("platform#3"))
				Expect(refs).To(Equal([]string{"platform#1", "platform#2", "platform#4"}))
			})
		})

		It("lists a dropped predecessor with no result", func(ctx SpecContext) {
			node := handoff(ctx)
			res, err := f.graph().GetInputs(ctx, &skiftv1.GetInputsRequest{Project: "platform", Node: node})
			Expect(err).NotTo(HaveOccurred())
			dropped := res.GetInputs()[2]
			Expect(dropped.GetNode().GetReference()).To(Equal("platform#4"))
			Expect(dropped.GetNode().GetStatus()).To(Equal(skiftv1.Status_STATUS_DROPPED))
			Expect(dropped.GetResult()).To(BeNil())
			Expect(dropped.GetBytes()).To(BeZero())
		})

		It("returns references, titles and sizes without bodies in the summary view", func(ctx SpecContext) {
			node := handoff(ctx)
			res, err := f.graph().GetInputs(ctx, &skiftv1.GetInputsRequest{
				Project: "platform", Node: node, View: skiftv1.View_VIEW_SUMMARY,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetInputs()).To(HaveLen(3))
			for i, title := range []string{"Alpha", "Beta", "Epsilon"} {
				Expect(res.GetInputs()[i].GetNode().GetTitle()).To(Equal(title))
				Expect(res.GetInputs()[i].GetNode().GetReference()).NotTo(BeEmpty())
				Expect(res.GetInputs()[i].GetResult()).To(BeNil())
			}
			Expect(res.GetInputs()[0].GetBytes()).To(Equal(int64(len("alpha"))))
			Expect(res.GetInputs()[1].GetBytes()).To(Equal(int64(len("beta"))))
			raw, err := protojson.Marshal(res)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("alpha"))
		})

		It("reports a missing node as not found", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			_, err := f.graph().GetInputs(ctx, &skiftv1.GetInputsRequest{Project: "platform", Node: "#9"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		})
	})

	Describe("ListNodes", func() {
		It("filters by status, kind, labels, and parent, and pages by number", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx,
				createOpWith(&skiftv1.CreateNodeOp{Alias: "a", Title: "A", Kind: "bug", Labels: []string{"infra"}}),
				createOpWith(&skiftv1.CreateNodeOp{Alias: "b", Title: "B", Parent: "a"}),
				createOpWith(&skiftv1.CreateNodeOp{Alias: "c", Title: "C", Labels: []string{"infra", "urgent"}}),
			)
			f.mustApply(ctx, completeOp("#3", "done"))
			list := func(req *skiftv1.ListNodesRequest) *skiftv1.ListNodesResponse {
				GinkgoHelper()
				if req.Filter == nil {
					req.Filter = &skiftv1.NodeFilter{}
				}
				req.Filter.Projects = []string{"platform"}
				res, err := f.graph().ListNodes(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				return res
			}

			Expect(numbers(list(&skiftv1.ListNodesRequest{}).GetNodes())).To(Equal([]int64{1, 2, 3}))
			Expect(numbers(list(&skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Status: skiftv1.Status_STATUS_DONE}}).GetNodes())).To(Equal([]int64{3}))
			Expect(numbers(list(&skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Kinds: []string{"bug"}}}).GetNodes())).To(Equal([]int64{1}))
			Expect(numbers(list(&skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Labels: []string{"infra"}}}).GetNodes())).To(Equal([]int64{1, 3}))
			Expect(numbers(list(&skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Parent: "#1"}}).GetNodes())).To(Equal([]int64{2}))

			page := list(&skiftv1.ListNodesRequest{PageSize: 2})
			Expect(numbers(page.GetNodes())).To(Equal([]int64{1, 2}))
			Expect(page.GetNextPageToken()).NotTo(BeEmpty())
			last := list(&skiftv1.ListNodesRequest{PageSize: 2, PageToken: page.GetNextPageToken()})
			Expect(numbers(last.GetNodes())).To(Equal([]int64{3}))
			Expect(last.GetNextPageToken()).To(BeEmpty())

			_, err := f.graph().ListNodes(ctx, &skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Projects: []string{"platform"}}, PageToken: "garbage"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			_, err = f.graph().ListNodes(ctx, &skiftv1.ListNodesRequest{Filter: &skiftv1.NodeFilter{Projects: []string{"platform"}}, PageSize: 5000})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeResourceExhausted))
		})
	})

	Describe("Explain", func() {
		It("returns structured reasons, and none once the node is ready", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "First"), createOp("b", "Second"), edgeOp("a", "b"))

			res, err := f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetNode().GetBlocked()).To(BeTrue())
			Expect(res.GetReasons()).To(HaveLen(1))
			blocked := res.GetReasons()[0].GetBlocked()
			Expect(blocked.GetBlocker().GetNumber()).To(BeEquivalentTo(1))
			Expect(blocked.GetBlocker().GetReady()).To(BeTrue(), "the blocker itself is ready")
			Expect(blocked.GetGate()).To(BeFalse())

			f.mustApply(ctx, completeOp("#1", "done"))
			res, err = f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetReasons()).To(BeEmpty())
			Expect(res.GetNode().GetReady()).To(BeTrue())
		})
	})

	Describe("Search", func() {
		It("finds nodes by their text with a marked snippet", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Rotate the token store"), createOp("b", "Unrelated"))

			res, err := f.graph().Search(ctx, &skiftv1.SearchRequest{Query: "token"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetHits()).To(HaveLen(1))
			Expect(res.GetHits()[0].GetNode().GetNumber()).To(BeEquivalentTo(1))
			Expect(res.GetHits()[0].GetSnippet()).To(ContainSubstring("<b>token</b>"))
			Expect(res.GetNextPageToken()).NotTo(BeEmpty(), "a caller pages until a page is empty")

			_, err = f.graph().Search(ctx, &skiftv1.SearchRequest{Query: " "})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})
	})

	Describe("CreateProject", func() {
		It("derives a lowercase slug from the title and disambiguates on collision", func(ctx SpecContext) {
			first := f.project(ctx, "OAuth Spike!")
			Expect(first.GetSlug()).To(Equal("oauth-spike"))
			Expect(first.GetId()).NotTo(BeEmpty())
			Expect(first.GetOrgId()).To(Equal(f.org))
			Expect(first.GetPriority()).To(Equal(skiftv1.Priority_PRIORITY_P2))
			Expect(first.GetNodeCounter()).To(BeEquivalentTo(1))

			second := f.project(ctx, "OAuth Spike!")
			Expect(second.GetSlug()).To(Equal("oauth-spike-2"))
			Expect(second.GetId()).NotTo(Equal(first.GetId()))

			res, err := f.graph().CreateProject(ctx, &skiftv1.CreateProjectRequest{RequestId: newID(), Title: "Third", Slug: "My Slug/Here"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetProject().GetSlug()).To(Equal("my-slug-here"))
		})

		It("replays a repeated request id and lets an agent create a project", func(ctx SpecContext) {
			req := &skiftv1.CreateProjectRequest{RequestId: newID(), Title: "Once"}
			first, err := f.graph().CreateProject(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			again, err := f.graph().CreateProject(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.GetProject().GetId()).To(Equal(first.GetProject().GetId()))

			f.as(f.agent)
			res, err := f.graph().CreateProject(ctx, &skiftv1.CreateProjectRequest{RequestId: newID(), Title: "Agent spike"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetProject().GetSlug()).To(Equal("agent-spike"))

			_, err = f.graph().CreateProject(ctx, &skiftv1.CreateProjectRequest{RequestId: newID()})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a title is required")
		})

		It("Scenario: A project knows its repository", func(ctx SpecContext) {
			By("given a project created with a vcs_url")
			res, err := f.graph().CreateProject(ctx, &skiftv1.CreateProjectRequest{
				RequestId: newID(), Title: "Repo", VcsUrl: "https://gitlab.example/x/y.git",
			})
			Expect(err).NotTo(HaveOccurred())

			By("when the project is shown")
			shown, err := f.graph().GetProject(ctx, &skiftv1.GetProjectRequest{Project: res.GetProject().GetSlug()})
			Expect(err).NotTo(HaveOccurred())

			By("then the URL is printed")
			Expect(shown.GetProject().GetVcsUrl()).To(Equal("https://gitlab.example/x/y.git"))

			_, err = f.graph().CreateProject(ctx, &skiftv1.CreateProjectRequest{RequestId: newID(), Title: "Bad", VcsUrl: "not a url"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err.Error()).To(ContainSubstring("vcs_url"))
		})
	})

	Describe("UpdateProject", func() {
		It("Scenario: A malformed URL is refused", func(ctx SpecContext) {
			By("given a project")
			p := f.project(ctx, "Platform")

			By("when it is updated with vcs_url \"not a url\"")
			_, err := f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{
				RequestId: newID(), Project: p.GetSlug(), VcsUrl: ptr("not a url"),
			})

			By("then the update is refused naming vcs_url")
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err.Error()).To(ContainSubstring("vcs_url"))
		})

		It("sets the repository, clears it on an empty value, leaves it alone when unset, and is a person's", func(ctx SpecContext) {
			p := f.project(ctx, "Platform")
			set, err := f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{
				RequestId: newID(), Project: "platform", VcsUrl: ptr("https://gitlab.example/x/y.git"),
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(set.GetProject().GetVcsUrl()).To(Equal("https://gitlab.example/x/y.git"))
			Expect(set.GetProject().GetId()).To(Equal(p.GetId()))

			same, err := f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{RequestId: newID(), Project: "platform"})
			Expect(err).NotTo(HaveOccurred())
			Expect(same.GetProject().GetVcsUrl()).To(Equal("https://gitlab.example/x/y.git"), "an unset field is left alone")

			cleared, err := f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{
				RequestId: newID(), Project: "platform", VcsUrl: ptr(""),
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(cleared.GetProject().GetVcsUrl()).To(BeEmpty())

			f.as(f.agent)
			_, err = f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{
				RequestId: newID(), Project: "platform", VcsUrl: ptr("https://gitlab.example/x/y.git"),
			})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), "an agent may not change a project's repository")
		})
	})

	Describe("traits", func() {
		declare := func(ctx SpecContext, traits ...*skiftv1.Trait) (*skiftv1.UpdateProjectResponse, error) {
			return f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{
				RequestId: newID(), Project: "platform", Traits: &skiftv1.Traits{Traits: traits},
			})
		}
		schema := func(raw string) *structpb.Value {
			GinkgoHelper()
			v := &structpb.Value{}
			Expect(v.UnmarshalJSON([]byte(raw))).To(Succeed())
			return v
		}
		// equalTraits matches traits as protos, in order.
		equalTraits := func(want ...*skiftv1.Trait) OmegaMatcher {
			return WithTransform(func(got []*skiftv1.Trait) bool {
				if len(got) != len(want) {
					return false
				}
				for i := range got {
					if !proto.Equal(got[i], want[i]) {
						return false
					}
				}
				return true
			}, BeTrue())
		}
		votes := func() *skiftv1.Trait {
			return &skiftv1.Trait{
				Namespace: "stead.ing/votes", Summary: "One vote per voter.", Guide: "Vote with your session id as the key.",
				Schema: schema(`{"properties": {"value": {"const": true}}}`),
			}
		}

		BeforeEach(func(ctx SpecContext) { f.project(ctx, "Platform") })

		It("answers a project's reads with whole traits, and every other response with their summaries", func(ctx SpecContext) {
			set, err := declare(ctx, votes())
			Expect(err).NotTo(HaveOccurred())
			Expect(set.GetProject().GetTraits()).To(equalTraits(votes()))

			got, err := f.graph().GetProject(ctx, &skiftv1.GetProjectRequest{Project: "platform"})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.GetProject().GetTraits()).To(equalTraits(votes()))

			listed, err := f.graph().ListProjects(ctx, &skiftv1.ListProjectsRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(listed.GetProjects()[0].GetTraits()).To(equalTraits(&skiftv1.Trait{Namespace: "stead.ing/votes", Summary: "One vote per voter."}))

			By("and an update that leaves traits unset leaves them alone, while an empty list clears them")
			same, err := f.graph().UpdateProject(ctx, &skiftv1.UpdateProjectRequest{RequestId: newID(), Project: "platform"})
			Expect(err).NotTo(HaveOccurred())
			Expect(same.GetProject().GetTraits()).To(HaveLen(1))
			cleared, err := declare(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(cleared.GetProject().GetTraits()).To(BeEmpty())
		})

		It("refuses a declaration that does not compile, an agent's declaration and an entry its schema refuses, by their codes", func(ctx SpecContext) {
			_, err := declare(ctx, &skiftv1.Trait{Namespace: "stead.ing/votes", Summary: "Votes.", Schema: schema(`{"pattern": "("}`)})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err.Error()).To(ContainSubstring("stead.ing/votes"))

			f.as(f.agent)
			_, err = declare(ctx, votes())
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))

			f.as(f.user)
			_, err = declare(ctx, votes())
			Expect(err).NotTo(HaveOccurred())
			f.mustApply(ctx, createOp("a", "Feedback"))
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_SetEntry{SetEntry: &skiftv1.SetEntryOp{
				Node: "#1", Namespace: "stead.ing/votes", Key: "s1", Value: structpb.NewNumberValue(3),
			}}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err.Error()).To(SatisfyAll(ContainSubstring("stead.ing/votes"), ContainSubstring(`"s1"`)))
		})
	})

	Describe("GetProject", func() {
		It("resolves a slug or an id and reports a missing project as not found", func(ctx SpecContext) {
			created := f.project(ctx, "Platform")
			bySlug, err := f.graph().GetProject(ctx, &skiftv1.GetProjectRequest{Project: "platform"})
			Expect(err).NotTo(HaveOccurred())
			Expect(bySlug.GetProject().GetId()).To(Equal(created.GetId()))
			byID, err := f.graph().GetProject(ctx, &skiftv1.GetProjectRequest{Project: created.GetId()})
			Expect(err).NotTo(HaveOccurred())
			Expect(byID.GetProject().GetSlug()).To(Equal("platform"))

			_, err = f.graph().GetProject(ctx, &skiftv1.GetProjectRequest{Project: "nowhere"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			_, err = f.graph().GetProject(ctx, &skiftv1.GetProjectRequest{})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})
	})

	Describe("ListProjects", func() {
		It("hides archived projects unless asked, and pages", func(ctx SpecContext) {
			for _, title := range []string{"One", "Two", "Three"} {
				f.project(ctx, title)
			}
			_, err := f.graph().ArchiveProject(ctx, &skiftv1.ArchiveProjectRequest{RequestId: newID(), Project: "two"})
			Expect(err).NotTo(HaveOccurred())
			slugs := func(res *skiftv1.ListProjectsResponse) []string {
				out := []string{}
				for _, p := range res.GetProjects() {
					out = append(out, p.GetSlug())
				}
				return out
			}

			active, err := f.graph().ListProjects(ctx, &skiftv1.ListProjectsRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(slugs(active)).To(Equal([]string{"three", "one"}))

			all, err := f.graph().ListProjects(ctx, &skiftv1.ListProjectsRequest{IncludeArchived: true, PageSize: 2})
			Expect(err).NotTo(HaveOccurred())
			Expect(slugs(all)).To(Equal([]string{"three", "two"}))
			rest, err := f.graph().ListProjects(ctx, &skiftv1.ListProjectsRequest{IncludeArchived: true, PageSize: 2, PageToken: all.GetNextPageToken()})
			Expect(err).NotTo(HaveOccurred())
			Expect(slugs(rest)).To(Equal([]string{"one"}))
			Expect(rest.GetNextPageToken()).To(BeEmpty())
		})
	})

	Describe("ArchiveProject", func() {
		It("makes the project read-only and is a user's to do", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Work"))

			f.as(f.agent)
			_, err := f.graph().ArchiveProject(ctx, &skiftv1.ArchiveProjectRequest{RequestId: newID(), Project: "platform"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))

			f.as(f.user)
			res, err := f.graph().ArchiveProject(ctx, &skiftv1.ArchiveProjectRequest{RequestId: newID(), Project: "platform"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.GetProject().GetArchivedAt()).NotTo(BeNil())

			_, err = f.apply(ctx, "platform", createOp("b", "Too late"))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))

			explained, err := f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(HaveLen(1))
			Expect(explained.GetReasons()[0].GetArchived().GetProject().GetSlug()).To(Equal("platform"))
		})
	})

	Describe("HoldProject and UnholdProject", func() {
		It("parks a project's open work and returns it, and is a user's to do", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Work"), createOp("b", "More work"))

			f.as(f.agent)
			_, err := f.graph().HoldProject(ctx, &skiftv1.HoldProjectRequest{RequestId: newID(), Project: "platform", Reason: "not this quarter"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))

			f.as(f.user)
			_, err = f.graph().HoldProject(ctx, &skiftv1.HoldProjectRequest{RequestId: newID(), Project: "platform"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a reason is required")
			_, err = f.graph().HoldProject(ctx, &skiftv1.HoldProjectRequest{RequestId: newID(), Project: "nowhere", Reason: "parked"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))

			held, err := f.graph().HoldProject(ctx, &skiftv1.HoldProjectRequest{RequestId: newID(), Project: "platform", Reason: "not this quarter"})
			Expect(err).NotTo(HaveOccurred())
			Expect(held.GetHeldCount()).To(BeEquivalentTo(2))
			Expect(held.GetProject().GetHold().GetReason()).To(Equal("not this quarter"))
			Expect(held.GetProject().GetHold().GetBy()).To(Equal(f.user.ID))
			Expect(held.GetProject().GetArchivedAt()).To(BeNil())

			ready, err := f.work().Ready(ctx, &skiftv1.ReadyRequest{Filter: &skiftv1.NodeFilter{Projects: []string{"platform"}}})
			Expect(err).NotTo(HaveOccurred())
			Expect(ready.GetNodes()).To(BeEmpty())
			Expect(ready.GetHeldCount()).To(BeEquivalentTo(2), "an empty page says whether the work is parked or finished")
			f.project(ctx, "Other")
			_, err = f.apply(ctx, "other", createOp("c", "Elsewhere"))
			Expect(err).NotTo(HaveOccurred())
			_, err = f.graph().HoldProject(ctx, &skiftv1.HoldProjectRequest{RequestId: newID(), Project: "other", Reason: "also parked"})
			Expect(err).NotTo(HaveOccurred())
			across, err := f.work().Ready(ctx, &skiftv1.ReadyRequest{Filter: &skiftv1.NodeFilter{}})
			Expect(err).NotTo(HaveOccurred())
			Expect(across.GetNodes()).To(BeEmpty())
			Expect(across.GetHeldCount()).To(BeEquivalentTo(3), "summed over every project when none is named")
			explained, err := f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(HaveLen(1))
			Expect(explained.GetReasons()[0].GetProjectHeld().GetProject().GetSlug()).To(Equal("platform"))
			Expect(explained.GetReasons()[0].GetProjectHeld().GetProject().GetHold().GetReason()).To(Equal("not this quarter"))

			_, err = f.apply(ctx, "platform", createOp("c", "Planned while parked"))
			Expect(err).NotTo(HaveOccurred(), "a held project stays writable")

			released, err := f.graph().UnholdProject(ctx, &skiftv1.UnholdProjectRequest{RequestId: newID(), Project: "platform", Reason: "green light"})
			Expect(err).NotTo(HaveOccurred())
			Expect(released.GetProject().GetHold()).To(BeNil())
			ready, err = f.work().Ready(ctx, &skiftv1.ReadyRequest{Filter: &skiftv1.NodeFilter{Projects: []string{"platform"}}})
			Expect(err).NotTo(HaveOccurred())
			Expect(numbers(ready.GetNodes())).To(ConsistOf(int64(1), int64(2), int64(3)))
		})
	})

	Describe("Focus and ClearFocus", func() {
		It("parks everything outside the keep-set of a scope and releases only its own sweep", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.project(ctx, "Other")
			f.mustApply(ctx, createOp("a", "A"), createOp("b", "B"))
			_, err := f.apply(ctx, "other", createOp("c", "C"))
			Expect(err).NotTo(HaveOccurred())

			f.as(f.agent)
			_, err = f.graph().Focus(ctx, &skiftv1.FocusRequest{RequestId: newID(), Keep: []string{"platform"}, Reason: "platform week"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
			f.as(f.user)

			By("an organization-wide sweep keeps projects")
			org, err := f.graph().Focus(ctx, &skiftv1.FocusRequest{RequestId: newID(), Keep: []string{"platform"}, Reason: "platform week"})
			Expect(err).NotTo(HaveOccurred())
			Expect(org.GetHeldCount()).To(BeEquivalentTo(1))
			Expect(org.GetGroup()).NotTo(BeEmpty())
			explained, err := f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "other", Node: "#1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(HaveLen(1))
			Expect(explained.GetReasons()[0].GetProjectHeld().GetProject().GetSlug()).To(Equal("other"))

			By("a project-scoped sweep keeps nodes")
			within, err := f.graph().Focus(ctx, &skiftv1.FocusRequest{RequestId: newID(), Project: "platform", Keep: []string{"#1"}, Reason: "this one first"})
			Expect(err).NotTo(HaveOccurred())
			Expect(within.GetHeldCount()).To(BeEquivalentTo(1))
			Expect(within.GetGroup()).NotTo(Equal(org.GetGroup()))
			explained, err = f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(HaveLen(1))
			Expect(explained.GetReasons()[0].GetHeld().GetHold().GetReason()).To(Equal("this one first"))

			By("each scope clears on its own")
			cleared, err := f.graph().ClearFocus(ctx, &skiftv1.ClearFocusRequest{RequestId: newID(), Project: "platform", Reason: "done"})
			Expect(err).NotTo(HaveOccurred())
			Expect(cleared.GetReleasedCount()).To(BeEquivalentTo(1))
			explained, err = f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "other", Node: "#1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(HaveLen(1), "the organization's sweep is still in place")

			cleared, err = f.graph().ClearFocus(ctx, &skiftv1.ClearFocusRequest{RequestId: newID(), Reason: "week over"})
			Expect(err).NotTo(HaveOccurred())
			Expect(cleared.GetReleasedCount()).To(BeEquivalentTo(1))
			explained, err = f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "other", Node: "#1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(BeEmpty())

			_, err = f.graph().Focus(ctx, &skiftv1.FocusRequest{RequestId: newID(), Keep: []string{"platform"}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a reason is required")
		})
	})

	Describe("Operations the wire converts", func() {
		It("carries holds, comment edits, a priority and label change, a cascading drop, and a reopen", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx,
				createOp("a", "Epic"),
				createOpWith(&skiftv1.CreateNodeOp{Alias: "b", Title: "Child", Parent: "a", Labels: []string{"auth"}}),
				createOpWith(&skiftv1.CreateNodeOp{Alias: "c", Title: "Downstream", BlockedBy: []string{"a"}}),
				commentOp("a", "first draft"),
			)

			By("a hold on the epic parks the child, and a release returns it")
			_, err := f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_HoldNode{HoldNode: &skiftv1.HoldNodeOp{Node: "#1", Reason: "parked"}}})
			Expect(err).NotTo(HaveOccurred())
			explained, err := f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(HaveLen(1))
			held := explained.GetReasons()[0].GetHeld()
			Expect(held.GetNumber()).To(BeEquivalentTo(1))
			Expect(held.GetSelf()).To(BeFalse())
			Expect(held.GetHold().GetReason()).To(Equal("parked"))
			Expect(held.GetHold().GetBy()).To(Equal(f.user.ID))
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_UnholdNode{UnholdNode: &skiftv1.UnholdNodeOp{Node: "#1", Reason: "back"}}})
			Expect(err).NotTo(HaveOccurred())
			explained, err = f.graph().Explain(ctx, &skiftv1.ExplainRequest{Project: "platform", Node: "#2"})
			Expect(err).NotTo(HaveOccurred())
			Expect(explained.GetReasons()).To(BeEmpty())

			By("a comment keeps its revisions when edited, and records who resolved it")
			comments := f.getNode(ctx, "platform", "#1").GetComments()
			Expect(comments).To(HaveLen(1))
			id := comments[0].GetId()
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_EditComment{EditComment: &skiftv1.EditCommentOp{CommentId: id, Body: "second draft"}}})
			Expect(err).NotTo(HaveOccurred())
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_ResolveComment{ResolveComment: &skiftv1.ResolveCommentOp{CommentId: id}}})
			Expect(err).NotTo(HaveOccurred())
			comments = f.getNode(ctx, "platform", "#1").GetComments()
			Expect(comments).To(HaveLen(1))
			Expect(comments[0].GetBody()).To(Equal("second draft"))
			Expect(comments[0].GetRevisions()).To(HaveLen(1))
			Expect(comments[0].GetRevisions()[0].GetBody()).To(Equal("first draft"))
			Expect(comments[0].GetResolvedAt()).NotTo(BeNil())
			Expect(comments[0].GetResolvedBy()).To(Equal(f.user.ID))

			By("an update carries a new priority and an empty label set, which clears the labels")
			_, err = f.apply(ctx, "platform", updateOp(&skiftv1.UpdateNodeOp{Node: "#2", Priority: skiftv1.Priority_PRIORITY_P0.Enum(), Labels: &skiftv1.Labels{}}))
			Expect(err).NotTo(HaveOccurred())
			child := f.getNode(ctx, "platform", "#2").GetNode()
			Expect(child.GetPriority()).To(Equal(skiftv1.Priority_PRIORITY_P0))
			Expect(child.GetLabels()).To(BeEmpty())

			By("a drop with a cascade takes what the node blocks, and a reopen brings the node back")
			dropped, err := f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_DropNode{DropNode: &skiftv1.DropNodeOp{
				Node: "#1", Reason: skiftv1.DropReason_DROP_REASON_SUPERSEDED, Detail: "replaced", Cascade: &skiftv1.Cascade{MaxNodes: 10},
			}}})
			Expect(err).NotTo(HaveOccurred())
			Expect(dropped.GetDropped()).To(ConsistOf("platform#1", "platform#3"))
			Expect(f.getNode(ctx, "platform", "#3").GetNode().GetStatus()).To(Equal(skiftv1.Status_STATUS_DROPPED))
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{Op: &skiftv1.PatchOp_ReopenNode{ReopenNode: &skiftv1.ReopenNodeOp{Node: "#1", Reason: "not superseded after all"}}})
			Expect(err).NotTo(HaveOccurred())
			Expect(f.getNode(ctx, "platform", "#1").GetNode().GetStatus()).To(Equal(skiftv1.Status_STATUS_OPEN))

			By("an operation with nothing set is refused")
			_, err = f.apply(ctx, "platform", &skiftv1.PatchOp{})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})

		It("carries an artifact's text and reference parts and its metadata both ways", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Work"))
			metadata, err := structpb.NewStruct(map[string]any{"source": "spec", "lines": 12})
			Expect(err).NotTo(HaveOccurred())
			digest := "sha256:" + strings.Repeat("ab", 32)
			_, err = f.apply(ctx, "platform", attachOp("#1", &skiftv1.Artifact{
				Name: "notes", Description: "what was found", Metadata: metadata,
				Parts: []*skiftv1.Part{
					{Content: &skiftv1.Part_Text{Text: &skiftv1.TextPart{Text: "# Notes", MediaType: "text/markdown"}}},
					{Content: &skiftv1.Part_Reference{Reference: &skiftv1.ReferencePart{Uri: "s3://bucket/notes.tar", Digest: digest, Size: 4096, MediaType: "application/x-tar"}}},
				},
			}))
			Expect(err).NotTo(HaveOccurred())

			artifacts := f.getNode(ctx, "platform", "#1").GetArtifacts()
			Expect(artifacts).To(HaveLen(1))
			Expect(artifacts[0].GetName()).To(Equal("notes"))
			Expect(artifacts[0].GetDescription()).To(Equal("what was found"))
			Expect(artifacts[0].GetMetadata().AsMap()).To(HaveKeyWithValue("source", "spec"))
			Expect(artifacts[0].GetMetadata().AsMap()).To(HaveKeyWithValue("lines", BeNumerically("==", 12)))
			Expect(artifacts[0].GetParts()).To(HaveLen(2))
			Expect(artifacts[0].GetParts()[0].GetText().GetText()).To(Equal("# Notes"))
			Expect(artifacts[0].GetParts()[0].GetText().GetMediaType()).To(Equal("text/markdown"))
			Expect(artifacts[0].GetParts()[1].GetReference().GetUri()).To(Equal("s3://bucket/notes.tar"))
			Expect(artifacts[0].GetParts()[1].GetReference().GetDigest()).To(Equal(digest))
			Expect(artifacts[0].GetParts()[1].GetReference().GetSize()).To(BeEquivalentTo(4096))

			_, err = f.apply(ctx, "platform", attachOp("#1", &skiftv1.Artifact{Name: "bad", Parts: []*skiftv1.Part{{}}}))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a part with no content")
		})

		It("refuses status and held on a ready read or a claim, and a hold change without what it owes", func(ctx SpecContext) {
			f.project(ctx, "Platform")
			f.mustApply(ctx, createOp("a", "Work"))

			_, err := f.work().Ready(ctx, &skiftv1.ReadyRequest{Filter: &skiftv1.NodeFilter{Status: skiftv1.Status_STATUS_OPEN}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			_, err = f.work().ClaimNext(ctx, &skiftv1.ClaimNextRequest{RequestId: newID(), Filter: &skiftv1.NodeFilter{Held: true}, Harness: "spec", AgentRef: "spec"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))

			_, err = f.graph().UnholdProject(ctx, &skiftv1.UnholdProjectRequest{RequestId: newID(), Project: "platform"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a reason is required")
			_, err = f.graph().UnholdProject(ctx, &skiftv1.UnholdProjectRequest{RequestId: newID(), Project: "nowhere", Reason: "back"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			_, err = f.graph().ClearFocus(ctx, &skiftv1.ClearFocusRequest{RequestId: newID(), Project: "platform"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a reason is required")
			cleared, err := f.graph().ClearFocus(ctx, &skiftv1.ClearFocusRequest{RequestId: newID(), Project: "platform", Reason: "nothing to clear"})
			Expect(err).NotTo(HaveOccurred())
			Expect(cleared.GetReleasedCount()).To(BeZero(), "a scope with no sweep is a no-op, not a mistake")
		})
	})

	It("reports an identity no principal carries as unmapped", func(ctx SpecContext) {
		lookup := server.NewIdentityLookup(domain.NewService(testsupport.Store(f.pool), pol))
		_, err := lookup.LookupIdentity(ctx, interceptor.Identity{Scheme: interceptor.SchemeUnix, Value: "424242"})
		Expect(err).To(BeAssignableToTypeOf(&interceptor.UnmappedIdentityError{}))
		Expect(err.Error()).To(ContainSubstring("424242"))
	})

	It("refuses a call the transport did not attribute", func(ctx SpecContext) {
		bare := start(server.Config{}, server.Services{Graph: server.NewGraphService(domain.NewService(testsupport.Store(f.pool), pol))}, f.pool)
		_, err := bare.graph().GetProject(ctx, &skiftv1.GetProjectRequest{Project: "platform"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
	})
})

func ptr[T any](v T) *T { return &v }
