package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/structpb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/cli"
	"github.com/steading-ai/skift/internal/client"
)

var _ = Describe("skift mcp updates", Label("unit"), func() {
	var (
		s                   *stub
		socket              string
		held, epic, sibling *skiftv1.Node
		eventSeq            atomic.Int64
	)

	startMCP := func(args ...string) *mcpSession {
		GinkgoHelper()
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		stderr := &bytes.Buffer{}
		exit := make(chan int, 1)
		go func() {
			defer GinkgoRecover()
			exit <- cli.Run(append(args, "mcp"), inR, outW, stderr)
			Expect(outW.Close()).To(Succeed())
		}()
		m := newMCPSession(inW, outR, stderr, exit)
		DeferCleanup(func() {
			inW.Close() //nolint:errcheck // already closed by specs that end the session
		})
		return m
	}

	// event builds a change-stream event on a node.
	event := func(n *skiftv1.Node, op string, kind skiftv1.PrincipalKind, before, after map[string]any) *skiftv1.Event {
		GinkgoHelper()
		ev := &skiftv1.Event{
			Id: fmt.Sprintf("01JEV%021d", eventSeq.Add(1)), NodeId: n.GetId(), Op: op,
			PrincipalKind: kind, RequestId: fmt.Sprintf("someone-else-%d", eventSeq.Load()),
		}
		var err error
		if before != nil {
			ev.Before, err = structpb.NewStruct(before)
			Expect(err).NotTo(HaveOccurred())
		}
		if after != nil {
			ev.After, err = structpb.NewStruct(after)
			Expect(err).NotTo(HaveOccurred())
		}
		return ev
	}

	push := func(ev *skiftv1.Event) {
		GinkgoHelper()
		Eventually(s.feed).Should(BeSent(&skiftv1.WatchEventsResponse{Event: ev, Cursor: "c" + ev.GetId()}))
	}

	comment := func(n *skiftv1.Node, body string) *skiftv1.Event {
		return event(n, "add_comment", skiftv1.PrincipalKind_PRINCIPAL_KIND_AGENT, nil, map[string]any{"Body": body})
	}

	// updates calls the updates tool and returns its text, empty when it
	// has none.
	updates := func(m *mcpSession, args map[string]any) string {
		GinkgoHelper()
		return strings.Join(texts(m.send("tools/call", map[string]any{"name": "updates", "arguments": args})), "")
	}

	// settle waits until the session is watching n: it comments on n
	// until a comment comes through, then empties what is waiting. The
	// probes are numbered and events arrive in order, so once the last
	// one pushed is through, no other is still on its way.
	settle := func(m *mcpSession, n *skiftv1.Node) {
		GinkgoHelper()
		probes := 0
		seen := ""
		Eventually(func() string {
			probes++
			push(comment(n, fmt.Sprintf("probe %d", probes)))
			seen = updates(m, map[string]any{})
			return seen
		}, 5*time.Second, 50*time.Millisecond).Should(ContainSubstring("probe"))
		Eventually(func() string {
			seen += updates(m, map[string]any{})
			return seen
		}).Should(ContainSubstring(fmt.Sprintf(`"probe %d"`, probes)))
	}

	claim := func(m *mcpSession) string {
		GinkgoHelper()
		res := m.call("claim", map[string]any{})
		Expect(res.isError).To(BeFalse(), res.text)
		return res.decode()["lease"].(map[string]any)["id"].(string)
	}

	BeforeEach(func() {
		for _, k := range []string{client.EnvConfig, client.EnvSocket, client.EnvAddress, client.EnvProject} {
			GinkgoT().Setenv(k, "")
		}
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		s = newStub()
		s.feed = make(chan *skiftv1.WatchEventsResponse, 64)
		socket = serve(s)

		By("given a session holding platform#1, whose parent is platform#2, and platform#3 under the same parent")
		held = s.newNode("Wire the hooks")
		epic = s.newNode("Hooks epic")
		sibling = s.newNode("Another child")
		epic.Ready, sibling.Ready = false, false
		held.ParentId, sibling.ParentId = epic.GetId(), epic.GetId()
	})

	It("Scenario: A comment on the held node reaches the agent mid-task", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claim(m)
		settle(m, held)

		By("when another agent comments on platform#1")
		push(comment(held, "Try the v2 endpoint first.\nIt already handles retries."))

		By("then the next updates call names platform#1, the commenter and the start of the comment")
		var text string
		Eventually(func() string { text = updates(m, map[string]any{}); return text }).ShouldNot(BeEmpty())
		Expect(text).To(ContainSubstring(`platform#1: comment from an agent: "Try the v2 endpoint first."`))
		Expect(text).NotTo(ContainSubstring("It already handles retries"), "a summary quotes the first line only")

		By("and a second call returns nothing")
		Expect(updates(m, map[string]any{})).To(BeEmpty())
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("Scenario: A change to the epic reaches the agent, and siblings are not news", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claim(m)
		settle(m, epic)

		By("when platform#3, another child of platform#2, is edited")
		push(event(sibling, "update_node", skiftv1.PrincipalKind_PRINCIPAL_KIND_USER,
			map[string]any{"Title": "Another child", "Body": "old"}, map[string]any{"Title": "Another child", "Body": "new"}))

		By("and a person edits platform#2's body")
		push(event(epic, "update_node", skiftv1.PrincipalKind_PRINCIPAL_KIND_USER,
			map[string]any{"Title": "Hooks epic", "Body": "old direction"}, map[string]any{"Title": "Hooks epic", "Body": "new direction"}))

		By("then the agent hears that platform#2, parent of platform#1, was edited, and nothing about platform#3")
		var text string
		Eventually(func() string { text = updates(m, map[string]any{}); return text }).ShouldNot(BeEmpty())
		Expect(text).To(ContainSubstring("platform#2 (parent of platform#1): body changed by a person"))
		Expect(text).NotTo(ContainSubstring("platform#3"))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("watches a node that blocks the held one", func() {
		blocker := s.newNode("Blocker")
		blocker.Ready = false
		s.edges = append(s.edges, &skiftv1.Edge{From: blocker.GetId(), To: held.GetId(), Kind: skiftv1.EdgeKind_EDGE_KIND_BLOCKS})
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claim(m)
		settle(m, blocker)

		push(event(blocker, "reopen_node", skiftv1.PrincipalKind_PRINCIPAL_KIND_USER, nil, nil))
		var text string
		Eventually(func() string { text = updates(m, map[string]any{}); return text }).ShouldNot(BeEmpty())
		Expect(text).To(ContainSubstring("platform#4 (blocker of platform#1): reopened by a person"))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("Scenario: The agent hears that its node was dropped", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claim(m)
		settle(m, held)

		By("when platform#1 is dropped as superseded")
		ev := event(held, "drop_node", skiftv1.PrincipalKind_PRINCIPAL_KIND_USER, nil, nil)
		ev.Reason = "superseded"
		push(ev)

		By("then the agent hears it was dropped, and why")
		Eventually(func() string { return updates(m, map[string]any{}) }).Should(ContainSubstring("platform#1: dropped by a person (superseded)"))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("does not report the events this session caused itself", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claim(m)
		settle(m, held)

		By("given the session comments on its own node")
		res := m.call("comment", map[string]any{"ref": "#1", "body": "Halfway there."})
		Expect(res.isError).To(BeFalse(), res.text)
		own := last[*skiftv1.ApplyPatchRequest](s).GetRequestId()
		Expect(own).NotTo(BeEmpty())

		By("when the stream delivers that comment, and then someone else's")
		mine := comment(held, "Halfway there.")
		mine.RequestId = own
		push(mine)
		push(comment(held, "Someone else's note"))

		By("then only the other comment is reported")
		var text string
		Eventually(func() string { text = updates(m, map[string]any{}); return text }).ShouldNot(BeEmpty())
		Expect(text).To(ContainSubstring("Someone else's note"))
		Expect(text).NotTo(ContainSubstring("Halfway there."))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("answers a hook in the hook's own shape, and with nothing when there is nothing", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claim(m)
		settle(m, held)

		By("with nothing waiting, the hook gets no text, so nothing is added to the context")
		res := m.send("tools/call", map[string]any{"name": "updates", "arguments": map[string]any{"hook_event": "PostToolUse"}})
		Expect(res).NotTo(HaveKeyWithValue("isError", true))
		Expect(texts(res)).To(BeEmpty())

		By("with a summary waiting, the hook gets one JSON object carrying it as additionalContext")
		push(comment(held, "Look at the retry budget."))
		var raw string
		Eventually(func() string {
			raw = updates(m, map[string]any{"hook_event": "PostToolUse"})
			return raw
		}).ShouldNot(BeEmpty())
		var out struct {
			HookSpecificOutput struct {
				HookEventName     string `json:"hookEventName"`
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		Expect(json.Unmarshal([]byte(raw), &out)).To(Succeed(), raw)
		Expect(out.HookSpecificOutput.HookEventName).To(Equal("PostToolUse"))
		Expect(out.HookSpecificOutput.AdditionalContext).To(ContainSubstring("Look at the retry budget."))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("holds a stream open only while the session holds a lease", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()

		By("with no lease held, no stream is open")
		Consistently(s.streams.Load, 300*time.Millisecond).Should(BeZero())
		Expect(count[*skiftv1.WatchEventsRequest](s)).To(BeZero())

		By("a claim opens one")
		lease := claim(m)
		Eventually(s.streams.Load).Should(Equal(int32(1)))

		By("and releasing the last lease closes it")
		res := m.call("release", map[string]any{"lease_id": lease, "reason": "preempted"})
		Expect(res.isError).To(BeFalse(), res.text)
		Eventually(s.streams.Load, 5*time.Second).Should(BeZero())
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("keeps a bounded number of summaries, and says how many it left out", func() {
		events := make([]*skiftv1.Event, 0, 25)
		for i := range 25 {
			events = append(events, comment(held, fmt.Sprintf("note %02d", i)))
		}

		text := cli.SummariesAfter(held.GetId(), held.GetReference(), events)

		Expect(strings.Count(text, "comment from")).To(Equal(20))
		Expect(text).To(ContainSubstring("note 19"))
		Expect(text).NotTo(ContainSubstring("note 20"))
		Expect(text).To(ContainSubstring("- and 5 more not shown"))
	})

	It("is what the plugin's PostToolUse hook calls after every tool call", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		tools := m.tools()
		Expect(m.closeStdin()).To(Equal(0))

		groups := readPluginHooks().Hooks["PostToolUse"]
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].Matcher).To(BeEmpty(), "every tool call, not some")
		Expect(groups[0].Hooks).To(HaveLen(1))
		h := groups[0].Hooks[0]
		Expect(h.Type).To(Equal("mcp_tool"))
		Expect(h.Server).To(Equal("plugin:skift:skift"))
		Expect(h.Tool).To(Equal("updates"))
		Expect(tools).To(HaveKey(h.Tool))
		Expect(h.Input).To(Equal(map[string]string{"hook_event": "${hook_event_name}"}))
	})
})
