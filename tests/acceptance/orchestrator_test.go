package acceptance_test

import (
	"context"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/testsupport"
)

// deployForOrchestrator is a deployment whose host is an orchestrator, as
// an operator sets one up: the person is bootstrapped first, reached from
// the laptop, and then the orchestrator under the uid it runs as.
func deployForOrchestrator(ctx context.Context) *deployment {
	GinkgoHelper()
	url := pg.EmptyDatabase(ctx)
	uid := os.Getuid()
	for _, args := range [][]string{
		{"admin", "migrate"},
		{"admin", "bootstrap", strconv.Itoa(uid + 1), "acme", "--tailscale-node", laptopNode},
		{"admin", "bootstrap", "--kind", "orchestrator", strconv.Itoa(uid), "acme"},
	} {
		session := operate(url, args...)
		Expect(session.ExitCode()).To(BeZero(), "skift %v: %s", args, session.Err.Contents())
	}
	pool, err := pgxpool.New(ctx, url)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(pool.Close)
	return deployOn(pool)
}

var _ = Describe("An orchestrator principal", Label(testsupport.DBLabel), func() {
	It("Scenario: An orchestrator works a node and reports what it cost", func(ctx SpecContext) {
		d := deployForOrchestrator(ctx)

		By("given work a person filed")
		d.laptop.createProject("Platform")
		d.laptop.patch(request(platform, createOp("work", "Do the work")))
		stream := d.laptop.events(platform, "")
		Expect(stream.next().GetEvent()).To(BeNil(), "a stream from now opens with a position alone")

		By("when the orchestrator claims it, estimates it, reports usage and completes it")
		claimed := d.host.claim()
		node, lease := ref(claimed.GetNode()), claimed.GetLease().GetId()
		d.host.patch(request(platform, &skiftv1.PatchOp{Op: &skiftv1.PatchOp_EstimateNode{EstimateNode: &skiftv1.EstimateNodeOp{
			Node: node, InputTokens: 1000, Basis: "one like it",
		}}}), "--lease", lease)
		d.host.call(&skiftv1.ReportUsageResponse{}, "usage", "report", "--project", platform, node,
			"--lease", lease, "--model", "a-model", "--input", "1200", "--output", "340")
		d.host.call(&skiftv1.ApplyPatchResponse{}, "complete", "--project", platform, node, "--lease", lease, "--result", "Done.")

		By("then the node is done and carries the cost")
		shown := d.laptop.show(node)
		Expect(shown.GetNode().GetStatus()).To(Equal(skiftv1.Status_STATUS_DONE))
		actual := shown.GetUsage().GetActual()
		Expect(actual).To(HaveLen(1))
		Expect(actual[0].GetInputTokens()).To(Equal(int64(1200)))
		Expect(actual[0].GetOutputTokens()).To(Equal(int64(340)))

		By("and each event says an orchestrator did it")
		for _, op := range []string{"claim_node", "estimate_node", "report_usage", "complete_node"} {
			ev := stream.nextEvent().GetEvent()
			for ev.GetOp() == "heartbeat_lease" {
				ev = stream.nextEvent().GetEvent()
			}
			Expect(ev.GetOp()).To(Equal(op))
			Expect(ev.GetPrincipalKind()).To(Equal(skiftv1.PrincipalKind_PRINCIPAL_KIND_ORCHESTRATOR))
		}
	})

	It("Scenario: An orchestrator is refused at a gate and a hold", func(ctx SpecContext) {
		d := deployForOrchestrator(ctx)

		By("given an orchestrator that parks its node behind a gate it files")
		d.laptop.createProject("Platform")
		d.laptop.patch(request(platform, createOp("deploy", "Deploy the new release")))
		filed := fileGate(d)
		gate := ref(filed.gate)
		Expect(d.host.show(gate).GetNode().GetHumanTouched()).To(BeFalse(), "an orchestrator's write is not a person's")

		By("when it tries to dispose of the gate, every attempt is refused")
		for name, op := range map[string]*skiftv1.PatchOp{
			"complete":   completeOp(gate, "Approving my own gate."),
			"drop":       dropOp(gate),
			"reclassify": updateOp(&skiftv1.UpdateNodeOp{Node: gate, AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_AGENT.Enum()}),
			"unlink":     removeEdgeOp(gate, ref(filed.node)),
		} {
			e := d.host.failPatch(request(platform, op), "--lease", filed.lease.GetId())
			Expect(e.Code).To(Equal("permission_denied"), "%s: %s", name, e.Message)
		}
		e := d.host.fail("", "claim", "--project", platform, "--assignee-kind", "user", "--harness", "acceptance")
		Expect(e.Code).To(Equal("permission_denied"))
		Expect(e.Message).To(ContainSubstring("an orchestrator may not claim gate"))

		By("and once it lets go of the node, so is placing a hold, or releasing one a person placed")
		d.host.call(&skiftv1.ReleaseResponse{}, "release", "--project", platform, filed.lease.GetId(), "--reason", "gate")
		d.laptop.createProject("Parked")
		e = d.host.fail("", "hold", "--project", platform, ref(filed.node), "--reason", "not now")
		Expect(e.Message).To(ContainSubstring("no rule permits orchestrator hold_node"))
		d.laptop.call(&skiftv1.HoldProjectResponse{}, "project", "hold", "parked", "--reason", "not this week")
		e = d.host.fail("", "project", "unhold", "parked", "--reason", "now")
		Expect(e.Message).To(ContainSubstring("no rule permits orchestrator unhold_project"))

		By("when a person answers the gate")
		Expect(d.host.ready("--assignee-kind", "agent")).To(BeEmpty())
		d.laptop.call(&skiftv1.ApplyPatchResponse{}, "complete", "--project", platform, gate, "--result", "Approved.")

		By("then the node is offered to the orchestrator again")
		Expect(d.host.claim().GetNode().GetNumber()).To(Equal(filed.node.GetNumber()))
	})
})
