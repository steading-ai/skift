package cli_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"
	"github.com/steading-ai/skift/internal/cli"
	"github.com/steading-ai/skift/internal/client"
	"github.com/steading-ai/skift/internal/codec"
)

// toolDescriptionBudget is the ceiling on the tool descriptions taken
// together. Every one of them is sent on tools/list and sits in the
// context window for the whole session, so the descriptions carry intent
// -- what a value means, what a tool does not do -- and the skift skill
// carries reference material. The ceiling keeps them a briefing rather
// than a manual: a description that needs more room is a sign the room
// belongs in the skill.
//
// It is a flat total because a context window is a flat resource: what a
// session pays for loading skift does not get larger because skift
// gained a tool. Moving it is a deliberate decision about that cost, not
// a consequence of adding one. toolDescriptionCeiling keeps any single
// description from eating the shared total; apply_patch is measured
// instead by the ceiling on its whole definition, because its
// description documents the patch language rather than one operation.
const (
	toolDescriptionBudget  = 7000
	toolDescriptionCeiling = 900
)

// mcpSession drives one skift mcp server over its stdio: JSON-RPC requests
// in, responses matched by id out. The server runs either in-process
// through cli.Run, or as the built binary when a spec needs to kill it.
type mcpSession struct {
	stdin  io.WriteCloser
	stderr *bytes.Buffer
	// exit receives the exit code once the server has stopped.
	exit chan int

	mu      sync.Mutex
	pending map[int64]chan map[string]any
	next    int64
}

// newMCPSession wires a session to the given streams and starts reading
// responses.
func newMCPSession(stdin io.WriteCloser, stdout io.Reader, stderr *bytes.Buffer, exit chan int) *mcpSession {
	m := &mcpSession{stdin: stdin, stderr: stderr, exit: exit, pending: map[int64]chan map[string]any{}}
	go func() {
		defer GinkgoRecover()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 1<<20), 1<<24)
		for scanner.Scan() {
			var res struct {
				ID     int64          `json:"id"`
				Result map[string]any `json:"result"`
				Error  map[string]any `json:"error"`
			}
			Expect(json.Unmarshal(scanner.Bytes(), &res)).To(Succeed(), "stdout was not JSON-RPC: %s", scanner.Text())
			m.mu.Lock()
			ch := m.pending[res.ID]
			delete(m.pending, res.ID)
			m.mu.Unlock()
			if ch != nil {
				if res.Error != nil {
					ch <- map[string]any{"error": res.Error}
				} else {
					ch <- res.Result
				}
			}
		}
	}()
	return m
}

// send writes one request and returns its result, or {"error": ...} for a
// JSON-RPC error.
func (m *mcpSession) send(method string, params any) map[string]any {
	GinkgoHelper()
	m.mu.Lock()
	m.next++
	id := m.next
	ch := make(chan map[string]any, 1)
	m.pending[id] = ch
	m.mu.Unlock()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	Expect(err).NotTo(HaveOccurred())
	_, err = m.stdin.Write(append(raw, '\n'))
	Expect(err).NotTo(HaveOccurred())
	var res map[string]any
	Eventually(ch, 10*time.Second).Should(Receive(&res), "no response to %s", method)
	return res
}

// notify writes one notification, which gets no reply.
func (m *mcpSession) notify(method string) {
	GinkgoHelper()
	_, err := fmt.Fprintf(m.stdin, `{"jsonrpc":"2.0","method":%q}`+"\n", method)
	Expect(err).NotTo(HaveOccurred())
}

// initialize performs the handshake as a client calling itself claude-code.
func (m *mcpSession) initialize() map[string]any {
	GinkgoHelper()
	res := m.send("initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "claude-code", "version": "1.0"},
	})
	Expect(res).NotTo(HaveKey("error"))
	m.notify("notifications/initialized")
	return res
}

// toolResult is one tools/call answer.
type toolResult struct {
	text    string
	isError bool
}

// decode parses the text as JSON.
func (r toolResult) decode() map[string]any {
	GinkgoHelper()
	var out map[string]any
	Expect(json.Unmarshal([]byte(r.text), &out)).To(Succeed(), "tool text was not JSON: %s", r.text)
	return out
}

// call invokes one tool.
func (m *mcpSession) call(tool string, args any) toolResult {
	GinkgoHelper()
	res := m.send("tools/call", map[string]any{"name": tool, "arguments": args})
	Expect(res).NotTo(HaveKey("error"), "tools/call %s was a protocol error: %v", tool, res["error"])
	content, _ := res["content"].([]any)
	Expect(content).To(HaveLen(1))
	first, _ := content[0].(map[string]any)
	Expect(first).To(HaveKeyWithValue("type", "text"))
	isError, _ := res["isError"].(bool)
	return toolResult{text: first["text"].(string), isError: isError}
}

// tools lists the advertised tools by name.
func (m *mcpSession) tools() map[string]map[string]any {
	GinkgoHelper()
	res := m.send("tools/list", map[string]any{})
	Expect(res).NotTo(HaveKey("error"))
	list, _ := res["tools"].([]any)
	out := map[string]map[string]any{}
	for _, t := range list {
		tool, _ := t.(map[string]any)
		out[tool["name"].(string)] = tool
	}
	return out
}

// closeStdin ends the session the way a harness does and waits for exit.
func (m *mcpSession) closeStdin() int {
	GinkgoHelper()
	Expect(m.stdin.Close()).To(Succeed())
	var code int
	Eventually(m.exit, 10*time.Second).Should(Receive(&code))
	return code
}

// patchOpVariants names the operations the PatchOp oneof declares, read
// from the descriptor so a spec never restates the contract.
func patchOpVariants() []string {
	fields := (&skiftv1.PatchOp{}).ProtoReflect().Descriptor().Oneofs().ByName("op").Fields()
	names := make([]string, 0, fields.Len())
	for i := range fields.Len() {
		names = append(names, string(fields.Get(i).Name()))
	}
	return names
}

// patchOpsBranches picks the ops schema apart into the operation schema of
// each oneOf branch, keyed by the operation the branch names, and asserts
// on the way that a branch names exactly one operation and requires it.
func patchOpsBranches(tool map[string]any) map[string]map[string]any {
	GinkgoHelper()
	properties := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	ops, _ := properties["ops"].(map[string]any)
	Expect(ops).To(HaveKeyWithValue("type", "array"))
	items, _ := ops["items"].(map[string]any)
	branches, _ := items["oneOf"].([]any)
	Expect(branches).NotTo(BeEmpty(), "the ops schema offers no operations")
	out := map[string]map[string]any{}
	for _, raw := range branches {
		branch, _ := raw.(map[string]any)
		Expect(branch).To(HaveKeyWithValue("additionalProperties", false))
		named, _ := branch["properties"].(map[string]any)
		Expect(named).To(HaveLen(1), "a branch names more than one operation")
		for name, schema := range named {
			Expect(branch["required"]).To(ConsistOf(name))
			out[name], _ = schema.(map[string]any)
			Expect(out[name]).NotTo(BeNil(), name)
		}
	}
	return out
}

// toAny is a list of strings as the any values a decoded JSON array holds.
func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

var _ = AfterSuite(func() {
	gexec.CleanupBuildArtifacts()
})

var _ = Describe("skift mcp", Label("unit"), func() {
	var (
		s      *stub
		socket string
	)

	// startMCP runs the server in-process on pipes.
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

	BeforeEach(func() {
		for _, k := range []string{client.EnvConfig, client.EnvSocket, client.EnvAddress, client.EnvProject} {
			GinkgoT().Setenv(k, "")
		}
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		s = newStub()
		socket = serve(s)
	})

	It("keeps concurrent stdio registry requests race-free", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		var calls sync.WaitGroup
		for _, method := range []string{"initialize", "tools/list", "tools/call"} {
			calls.Add(1)
			go func() {
				defer GinkgoRecover()
				defer calls.Done()
				for range 20 {
					switch method {
					case "initialize":
						m.initialize()
					case "tools/list":
						Expect(m.tools()).To(HaveKey("heartbeat"))
					case "tools/call":
						result := m.call("heartbeat", map[string]any{})
						Expect(result.isError).To(BeTrue(), "no lease is held")
					}
				}
			}()
		}
		calls.Wait()
		Expect(m.closeStdin()).To(Equal(0))
	})

	Describe("Scenario: A session claims and releases", func() {
		It("A session claims and releases", func() {
			By("given the MCP server started with a configured transport")
			s.newNode("Claimable work")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when the client claims a node")
			res := m.call("claim", map[string]any{"labels": []string{}})
			Expect(res.isError).To(BeFalse(), res.text)
			claimed := res.decode()
			Expect(claimed["node"]).To(HaveKeyWithValue("title", "Claimable work"))
			Expect(claimed["comments"]).To(HaveKeyWithValue("unresolved", BeNumerically("==", 1)), "the comments hint passes through")
			leaseID := claimed["lease"].(map[string]any)["id"].(string)
			Expect(leaseID).NotTo(BeEmpty())
			sent := last[*skiftv1.ClaimNextRequest](s)
			Expect(sent.GetHarness()).To(Equal("claude-code"), "the harness is what the client called itself")
			Expect(sent.GetSessionRef()).NotTo(BeEmpty(), "the server mints the session reference")

			By("and then closes stdin")
			Expect(m.closeStdin()).To(Equal(0), m.stderr.String())

			By("then the lease is released with a reason")
			released := last[*skiftv1.ReleaseRequest](s)
			Expect(released.GetLeaseId()).To(Equal(leaseID))
			Expect(released.GetReason()).To(Equal(skiftv1.ReleaseReason_RELEASE_REASON_CRASH))
			Expect(released.GetDetail()).To(ContainSubstring("stdin closed"))
			Expect(s.nodes[0].GetReady()).To(BeTrue(), "the node is back in the ready set")
		})
	})

	Describe("Scenario: Tool descriptions carry the reference syntax", func() {
		It("Tool descriptions carry the reference syntax", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when the client lists tools")
			tools := m.tools()

			By("then the patch tool description shows an example using an alias")
			patch := tools["apply_patch"]
			Expect(patch).NotTo(BeNil())
			description := patch["description"].(string)
			Expect(description).To(ContainSubstring(`"alias": "spike"`))
			Expect(description).To(ContainSubstring(`"blocked_by": ["spike"]`))
			Expect(description).To(ContainSubstring(`"from": "spike"`))
			Expect(description).To(ContainSubstring("#7"), "and the reference forms")
			Expect(description).To(ContainSubstring("slug#7"))
			Expect(description).To(ContainSubstring("org/slug#7"))
		})
	})

	Describe("the inputs tool", func() {
		It("says when to call it and that show_node does not include what it returns", func() {
			s.newNode("Alpha")
			s.newNode("Beta")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the tool's description")
			description := m.tools()["inputs"]["description"].(string)

			By("then it says to call it after claiming and before working")
			Expect(description).To(ContainSubstring("after claiming"))
			Expect(description).To(ContainSubstring("before doing the work"))

			By("and that show_node does not include this")
			Expect(description).To(ContainSubstring("show_node does not include it"))

			By("when it is called on a node")
			res := m.call("inputs", map[string]any{"ref": "#2"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.GetInputsRequest](s).GetNode()).To(Equal("#2"))
			Expect(res.text).To(ContainSubstring("result of Alpha"))

			By("and a summary view is sent as asked")
			Expect(m.call("inputs", map[string]any{"ref": "#2", "view": "summary"}).isError).To(BeFalse())
			Expect(last[*skiftv1.GetInputsRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_SUMMARY))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("the node_list tool", func() {
		// setup gives the stub a backlog with an open node carrying a
		// body, a done one, and a labelled one, which is enough to tell
		// the filters apart.
		setup := func() {
			s.newNode("Open work").Body = "the body of the open node"
			done := s.newNode("Finished work")
			done.Status, done.Ready = skiftv1.Status_STATUS_DONE, false
			done.Body = "the body of the done node"
			labelled := s.newNode("Backend work")
			labelled.Labels = []string{"backend"}
		}

		// references are the references of the nodes a result carries.
		references := func(r toolResult) []string {
			GinkgoHelper()
			Expect(r.isError).To(BeFalse(), r.text)
			nodes, _ := r.decode()["nodes"].([]any)
			out := []string{}
			for _, raw := range nodes {
				node, _ := raw.(map[string]any)
				out = append(out, node["reference"].(string))
			}
			return out
		}

		It("returns exactly the done nodes when asked for status done", func() {
			setup()
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when node_list is called with status done")
			res := m.call("node_list", map[string]any{"status": "done"})

			By("then the request carries that status and the project")
			Expect(last[*skiftv1.ListNodesRequest](s).GetFilter().GetStatus()).To(Equal(skiftv1.Status_STATUS_DONE))
			Expect(last[*skiftv1.ListNodesRequest](s).GetFilter().GetProjects()).To(Equal([]string{"platform"}))

			By("and only the done node comes back")
			Expect(references(res)).To(ConsistOf("platform#2"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("returns only nodes carrying the label", func() {
			setup()
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when node_list is called with the label backend")
			res := m.call("node_list", map[string]any{"labels": []string{"backend"}})

			By("then the request carries the label")
			Expect(last[*skiftv1.ListNodesRequest](s).GetFilter().GetLabels()).To(Equal([]string{"backend"}))

			By("and only the labelled node comes back")
			Expect(references(res)).To(ConsistOf("platform#3"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("carries no body for any node by default", func() {
			setup()
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when node_list is called with no view")
			res := m.call("node_list", map[string]any{})

			By("then it asked for a summary")
			Expect(last[*skiftv1.ListNodesRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_SUMMARY))

			By("and every node of the project came back with no body")
			Expect(references(res)).To(ConsistOf("platform#1", "platform#2", "platform#3"))
			for _, raw := range res.decode()["nodes"].([]any) {
				Expect(raw.(map[string]any)).NotTo(HaveKey("body"))
			}
			Expect(res.text).NotTo(ContainSubstring("the body of"))

			By("and a full view returns them when it is asked for")
			full := m.call("node_list", map[string]any{"view": "full"})
			Expect(last[*skiftv1.ListNodesRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_FULL))
			Expect(full.text).To(ContainSubstring("the body of the open node"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("declares its filters: status by enum, kind as free-form, and a view", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the tool's schema")
			tool := m.tools()["node_list"]
			props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)

			By("then status declares the statuses and kind says it is free-form")
			Expect(props["status"].(map[string]any)["enum"]).To(ConsistOf("open", "done", "dropped"))
			Expect(props["kind"].(map[string]any)).NotTo(HaveKey("enum"))
			Expect(props["kind"].(map[string]any)["description"]).To(ContainSubstring("Free-form"))

			By("and every filter skift node list takes is offered, with a view")
			Expect(props).To(HaveKey("assignee_kind"))
			Expect(props).To(HaveKey("labels"))
			Expect(props).To(HaveKey("parent"))
			Expect(props).To(HaveKey("projects"))
			Expect(props["view"].(map[string]any)["enum"]).To(ConsistOf("refs", "summary", "full"))

			By("and the description says what it does not do")
			description := tool["description"].(string)
			Expect(description).To(ContainSubstring("does not tell you what is ready"))
			Expect(description).To(ContainSubstring("no bodies"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Scenario: Each tool asks for the view its purpose needs", func() {
		It("Each tool asks for the view its purpose needs", func() {
			s.newNode("Viewed")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the tools advertise a view argument with the short names")
			tools := m.tools()
			for _, name := range []string{"ready", "search", "show_node", "inputs", "node_list", "apply_patch", "complete", "comment"} {
				props := tools[name]["inputSchema"].(map[string]any)["properties"].(map[string]any)
				Expect(props).To(HaveKey("view"), name)
				Expect(props["view"].(map[string]any)["enum"]).To(ConsistOf("refs", "summary", "full"), name)
			}

			By("when each tool is called without one")
			Expect(m.call("ready", map[string]any{}).isError).To(BeFalse())
			Expect(m.call("search", map[string]any{"query": "viewed"}).isError).To(BeFalse())
			Expect(m.call("show_node", map[string]any{"ref": "#1"}).isError).To(BeFalse())
			Expect(m.call("apply_patch", map[string]any{"ops": []any{map[string]any{"create_node": map[string]any{"title": "A", "body": "long"}}}}).isError).To(BeFalse())
			applied := last[*skiftv1.ApplyPatchRequest](s)
			Expect(m.call("comment", map[string]any{"ref": "#1", "body": "a note"}).isError).To(BeFalse())
			commented := last[*skiftv1.ApplyPatchRequest](s)
			Expect(m.call("complete", map[string]any{"ref": "#1", "result": "done"}).isError).To(BeFalse())
			completed := last[*skiftv1.ApplyPatchRequest](s)

			By("then ready and search ask for a summary, show_node for full, and the writes for refs")
			Expect(last[*skiftv1.ReadyRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_SUMMARY))
			Expect(last[*skiftv1.SearchRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_SUMMARY))
			Expect(last[*skiftv1.GetNodeRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_FULL))
			Expect(applied.GetView()).To(Equal(skiftv1.View_VIEW_REFS))
			Expect(applied.GetOps()[0].GetCreateNode().GetBody()).To(Equal("long"), "the view is taken out of the arguments, the patch is not")
			Expect(commented.GetView()).To(Equal(skiftv1.View_VIEW_REFS))
			Expect(completed.GetView()).To(Equal(skiftv1.View_VIEW_REFS))

			By("and a view given by short name is sent, and one that is not a view is refused")
			Expect(m.call("apply_patch", map[string]any{"view": "full", "ops": []any{map[string]any{"create_node": map[string]any{"title": "B"}}}}).isError).To(BeFalse())
			Expect(last[*skiftv1.ApplyPatchRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_FULL))
			Expect(m.call("ready", map[string]any{"view": "refs"}).isError).To(BeFalse())
			Expect(last[*skiftv1.ReadyRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_REFS))
			Expect(m.call("show_node", map[string]any{"ref": "#1", "view": "summary"}).isError).To(BeFalse())
			Expect(last[*skiftv1.GetNodeRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_SUMMARY))
			Expect(m.call("apply_patch", map[string]any{"view": "VIEW_FULL", "ops": []any{map[string]any{"create_node": map[string]any{"title": "C"}}}}).isError).To(BeFalse(), "the arguments are a message in protojson, so the enum's wire spelling is accepted too")
			Expect(last[*skiftv1.ApplyPatchRequest](s).GetView()).To(Equal(skiftv1.View_VIEW_FULL))
			res := m.call("ready", map[string]any{"view": "huge"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring(`view: "huge" is not one of full, refs, summary`))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Enum arguments declare their values", func() {
		It("every tool argument that maps to a proto enum lists the short forms", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the enum-valued fields of the request messages, by name")
			enums := requestEnums()
			Expect(enums).NotTo(BeEmpty())

			By("when the client lists the tool schemas")
			checked := 0
			for name, tool := range m.tools() {
				schema, _ := tool["inputSchema"].(map[string]any)
				props, _ := schema["properties"].(map[string]any)
				for prop, raw := range props {
					ed, ok := enums[prop]
					if !ok {
						continue
					}
					checked++

					By("then " + name + "." + prop + " carries the short forms of its enum")
					property, _ := raw.(map[string]any)
					values, _ := property["enum"].([]any)
					Expect(values).NotTo(BeEmpty(), "%s: %s declares no enum values", name, prop)
					legal := codec.EnumNames(ed)
					for _, v := range values {
						Expect(legal).To(ContainElement(v), "%s: %s: %v is not a short name of %s", name, prop, v, ed.FullName())
					}
				}
			}
			Expect(checked).To(BeNumerically(">=", 3), "no enum argument was found to check")

			By("and release.reason still declares release reasons, which the name alone no longer proves")
			schema, _ := m.tools()["release"]["inputSchema"].(map[string]any)
			props, _ := schema["properties"].(map[string]any)
			reason, _ := props["reason"].(map[string]any)
			values, _ := reason["enum"].([]any)
			Expect(values).NotTo(BeEmpty())
			Expect(toAny(codec.EnumNames(skiftv1.ReleaseReason(0).Descriptor()))).To(ContainElements(values...))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Scenario: The apply_patch description names exactly the PatchOp operations", func() {
		It("The apply_patch description names exactly the PatchOp operations", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the operations the PatchOp oneof declares")
			fields := skiftv1.File_skift_v1_service_proto.Messages().ByName("PatchOp").Oneofs().ByName("op").Fields()
			ops := map[string]bool{}
			for i := 0; i < fields.Len(); i++ {
				ops[string(fields.Get(i).Name())] = true
			}
			Expect(ops).NotTo(BeEmpty())

			By("when the client lists tools")
			description := m.tools()["apply_patch"]["description"].(string)

			By("then every operation appears in the description")
			for op := range ops {
				Expect(description).To(ContainSubstring(op))
			}

			By("and no word ending in _node or _edge in the description is absent from the oneof")
			for _, word := range regexp.MustCompile(`\b\w+_(?:node|edge)\b`).FindAllString(description, -1) {
				Expect(ops).To(HaveKey(word), "the description names %q, which is not a PatchOp operation", word)
			}
		})
	})

	Describe("Scenario: The ops schema has one branch per PatchOp operation", func() {
		It("The ops schema has one branch per PatchOp operation", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the operations the PatchOp oneof declares")
			variants := patchOpVariants()
			Expect(variants).NotTo(BeEmpty())

			By("when the client lists the tool schemas")
			branches := patchOpsBranches(m.tools()["apply_patch"])

			By("then the schema offers exactly one branch per operation, keyed by its name")
			names := make([]string, 0, len(branches))
			for name := range branches {
				names = append(names, name)
			}
			Expect(names).To(ConsistOf(variants), "the schema and the descriptor disagree on the operations")

			By("and each branch explains its operation in the words the proto uses")
			for name, branch := range branches {
				Expect(branch).To(HaveKeyWithValue("type", "object"), name)
				Expect(branch["description"]).To(BeAssignableToTypeOf(""), name)
				Expect(branch["description"]).NotTo(BeEmpty(), name)
			}
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Scenario: Each operation's schema names the fields it takes", func() {
		It("Each operation's schema names the fields it takes", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the ops schema apply_patch advertises")
			branches := patchOpsBranches(m.tools()["apply_patch"])

			By(`then update_node names its target "node", not "ref"`)
			update := branches["update_node"]
			Expect(update["properties"]).To(HaveKey("node"))
			Expect(update["properties"]).NotTo(HaveKey("ref"))
			Expect(update["required"]).To(ConsistOf("node"))

			By(`and add_edge names its ends "from" and "to"`)
			edge := branches["add_edge"]
			Expect(edge["properties"]).To(HaveKey("from"))
			Expect(edge["properties"]).To(HaveKey("to"))
			Expect(edge["required"]).To(ConsistOf("from", "to"))

			By("and create_node requires a title, having no node to name")
			create := branches["create_node"]
			Expect(create["required"]).To(ConsistOf("title"))
			Expect(create["properties"]).To(HaveKey("alias"))
			Expect(create["properties"]).To(HaveKey("blocked_by"))

			By("and every operation naming an existing node requires it")
			for _, name := range []string{"drop_node", "complete_node", "reopen_node", "attach_artifact", "add_comment"} {
				Expect(branches[name]["required"]).To(ContainElement("node"), name)
			}
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Scenario: Enum fields in the ops schema list their values in the short form", func() {
		It("Enum fields in the ops schema list their values in the short form", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the ops schema apply_patch advertises")
			branches := patchOpsBranches(m.tools()["apply_patch"])
			priorities := codec.EnumNames(skiftv1.Priority(0).Descriptor())
			reasons := codec.EnumNames(skiftv1.DropReason(0).Descriptor())

			By("then priority carries the priorities, wherever a node's priority is set")
			Expect(priorities).To(ConsistOf("p0", "p1", "p2", "p3", "p4"))
			for _, name := range []string{"create_node", "update_node"} {
				priority := branches[name]["properties"].(map[string]any)["priority"].(map[string]any)
				Expect(priority).To(HaveKeyWithValue("type", "string"), name)
				Expect(priority["enum"]).To(ConsistOf(toAny(priorities)), name)
			}

			By("and drop_node's reason carries the drop reasons")
			reason := branches["drop_node"]["properties"].(map[string]any)["reason"].(map[string]any)
			Expect(reason["enum"]).To(ConsistOf(toAny(reasons)))
			Expect(reasons).To(ContainElements("superseded", "not_viable", "no_longer_relevant"))
		})
	})

	Describe("Scenario: The apply_patch tool definition stays small enough to send", func() {
		It("The apply_patch tool definition stays small enough to send", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the tool as the client receives it")
			serialised, err := json.Marshal(m.tools()["apply_patch"])
			Expect(err).NotTo(HaveOccurred())

			By("then name, description, and schema together stay under 13 KB")
			// Most of it is the generated ops schema, which is why this
			// is the largest tool by far. The ceiling is flat for the
			// same reason the description budget is: it is what every
			// session pays, and raising it is a decision about that cost.
			Expect(len(serialised)).To(BeNumerically("<", 13*1024),
				"the apply_patch tool definition is %d bytes; it is in every context window that loads skift", len(serialised))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Scenario: Tool descriptions say what a value means", func() {
		It("Tool descriptions say what a value means", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			initialized := m.initialize()

			By("given the tools as the client receives them")
			tools := m.tools()
			description := func(tool string) string {
				GinkgoHelper()
				Expect(tools).To(HaveKey(tool))
				return tools[tool]["description"].(string)
			}
			property := func(tool, name string) string {
				GinkgoHelper()
				props := tools[tool]["inputSchema"].(map[string]any)["properties"].(map[string]any)
				Expect(props).To(HaveKey(name))
				return props[name].(map[string]any)["description"].(string)
			}

			By("then every tool that carries priority calls it advisory, names p2 as the default, and says it does not gate")
			for _, tool := range []string{"apply_patch", "ready", "claim", "search"} {
				Expect(description(tool)).To(ContainSubstring("advisory"), "%s does not say priority is advisory", tool)
				Expect(description(tool)).To(ContainSubstring("p2"), "%s does not name the default priority", tool)
			}
			Expect(description("apply_patch")).To(ContainSubstring("not a gate"))
			Expect(description("ready")).To(ContainSubstring("not a gate"))
			Expect(property("ready", "min_priority")).To(ContainSubstring("Advisory"))
			Expect(property("claim", "min_priority")).To(ContainSubstring("Advisory"))

			By("and kind is named free-form with its vocabulary called conventional")
			Expect(description("apply_patch")).To(ContainSubstring("free string"))
			Expect(description("apply_patch")).To(ContainSubstring("conventional"))
			for _, tool := range []string{"ready", "claim", "node_list"} {
				Expect(property(tool, "kind")).To(ContainSubstring("Free-form"), "%s does not say kind is free-form", tool)
				Expect(property(tool, "kind")).To(ContainSubstring("conventionally"), "%s does not call the vocabulary conventional", tool)
			}

			By("and assignee_kind user is named a gate, satisfied only by a user, pointing at the skill")
			for _, tool := range []string{"ready", "claim", "node_list"} {
				prop := property(tool, "assignee_kind")
				Expect(prop).To(ContainSubstring("gate"), "%s does not call a user node a gate", tool)
				Expect(prop).To(ContainSubstring("only by a user completing it"), "%s does not say how a gate is satisfied", tool)
				Expect(prop).To(ContainSubstring("skill"), "%s does not point at the gate guidance", tool)
			}
			Expect(description("claim")).To(ContainSubstring("gate"))
			Expect(description("claim")).To(ContainSubstring("skill"))

			By("and apply_patch says which way an edge points and what a child costs the parent")
			Expect(description("apply_patch")).To(ContainSubstring("must finish before"))
			Expect(description("apply_patch")).To(ContainSubstring("out of the ready set"))

			By("and claim says the lease id is carried by every later write")
			Expect(description("claim")).To(ContainSubstring("every later write to that node must carry"))

			By("and the instructions say the same about priority and kind in a line each")
			instructions := initialized["instructions"].(string)
			Expect(instructions).To(ContainSubstring("advisory"))
			Expect(instructions).To(ContainSubstring("p2 the default"))
			Expect(instructions).To(ContainSubstring("free string"))
			Expect(instructions).To(ContainSubstring("conventional"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("estimates and usage", func() {
		It("offers estimate_node as a patch operation and no usage-reporting tool", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given the tools the server advertises")
			tools := m.tools()

			By("then the tool names are exactly these, and none of them reports usage")
			Expect(slices.Sorted(maps.Keys(tools))).To(HaveExactElements(
				"apply_patch", "claim", "comment", "complete", "explain", "focus", "heartbeat",
				"hold", "inputs", "node_list", "project_create", "project_list", "project_show",
				"ready", "release", "search", "session", "show_node", "updates",
			), "the tool list changed; usage is the orchestrator's to report, so no tool here reports it")
			for name := range tools {
				Expect(name).NotTo(ContainSubstring("usage"), "%s reports usage, which is the orchestrator's", name)
			}

			By("and apply_patch offers estimate_node, with its basis and its counts")
			branches := patchOpsBranches(tools["apply_patch"])
			Expect(branches).To(HaveKey("estimate_node"))
			properties := branches["estimate_node"]["properties"].(map[string]any)
			Expect(properties).To(HaveKey("basis"))
			Expect(properties).To(HaveKey("input_tokens"))
			Expect(branches["estimate_node"]["required"]).To(ContainElement("node"))
			Expect(branches["estimate_node"]["description"]).To(ContainSubstring("expected to cost"))

			By("and the tool says who reports what an attempt actually cost")
			Expect(tools["apply_patch"]["description"]).To(ContainSubstring("the orchestrator\nreports actuals"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("Scenario: The tool descriptions stay a briefing rather than a manual", func() {
		It("The tool descriptions stay a briefing rather than a manual", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("given every tool description the server advertises")
			total := 0
			sizes := map[string]int{}
			for name, tool := range m.tools() {
				Expect(tool["description"]).To(BeAssignableToTypeOf(""), name)
				sizes[name] = len(tool["description"].(string))
				total += sizes[name]
			}

			By("then no one description takes more than its share")
			for name, size := range sizes {
				if name == "apply_patch" {
					continue
				}
				Expect(size).To(BeNumerically("<", toolDescriptionCeiling),
					"the %s description is %d characters; a description that needs more room is a sign the room belongs in the skill", name, size)
			}

			By("and they come to less than the ceiling together")
			Expect(total).To(BeNumerically("<", toolDescriptionBudget),
				"the tool descriptions total %d characters against a budget of %d; they are in every context window that loads skift, so intent belongs here and reference material belongs in the skift skill",
				total, toolDescriptionBudget)
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("the project tools", func() {
		It("Scenario: project_list lists the projects an agent may read", func() {
			By("given two projects, the second the more recently active, and an archived one")
			s.newProject("platform", "Platform")
			s.newProject("infra", "Infrastructure")
			s.newProject("retired", "Retired").ArchivedAt = timestamppb.Now()
			s.newNode("Some work")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when project_list is called")
			res := m.call("project_list", map[string]any{})
			Expect(res.isError).To(BeFalse(), res.text)
			projects, _ := res.decode()["projects"].([]any)

			By("then each project carries its slug, title, priority and node counter")
			first, _ := projects[0].(map[string]any)
			Expect(first).To(HaveKeyWithValue("slug", "infra"))
			Expect(first).To(HaveKeyWithValue("title", "Infrastructure"))
			Expect(first).To(HaveKeyWithValue("priority", "p2"))
			Expect(fmt.Sprint(first["node_counter"])).To(Equal("1"))

			By("and they come back most recently active first, archived ones left out")
			slugs := []string{}
			for _, raw := range projects {
				slugs = append(slugs, raw.(map[string]any)["slug"].(string))
			}
			Expect(slugs).To(Equal([]string{"infra", "platform"}))

			By("and the answer is the one skift project list gives")
			Expect(res.decode()).To(Equal(cliJSON(socket, "project", "list")))

			By("and archived projects come back when they are asked for")
			res = m.call("project_list", map[string]any{"include_archived": true})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.ListProjectsRequest](s).GetIncludeArchived()).To(BeTrue())
			Expect(res.decode()["projects"]).To(HaveLen(3))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("Scenario: project_show reads one project by slug", func() {
			By("given a project")
			s.newProject("platform", "Platform")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			By("when project_show is called with its slug")
			res := m.call("project_show", map[string]any{"project": "platform"})

			By("then the project comes back")
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.GetProjectRequest](s).GetProject()).To(Equal("platform"))
			project, _ := res.decode()["project"].(map[string]any)
			Expect(project).To(HaveKeyWithValue("slug", "platform"))
			Expect(project).To(HaveKeyWithValue("title", "Platform"))

			By("and with no slug it shows the current project")
			res = m.call("project_show", map[string]any{})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.GetProjectRequest](s).GetProject()).To(Equal("platform"))

			By("when project_show is called with an unknown slug")
			res = m.call("project_show", map[string]any{"project": "nowhere"})

			By("then it is a not-found error naming the slug")
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("not_found"))
			Expect(res.text).To(ContainSubstring(`"nowhere"`))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("Scenario: project_create creates a project and returns its slug", func() {
			m := startMCP("--socket", socket)
			m.initialize()

			By("when project_create is called with a title and a slug")
			res := m.call("project_create", map[string]any{"title": "Platform", "slug": "platform", "priority": "p1", "vcs_url": "https://gitlab.example/x/y.git"})

			By("then the project is created and its slug comes back")
			Expect(res.isError).To(BeFalse(), res.text)
			project, _ := res.decode()["project"].(map[string]any)
			Expect(project).To(HaveKeyWithValue("slug", "platform"))
			Expect(project).To(HaveKeyWithValue("title", "Platform"))
			Expect(project).To(HaveKeyWithValue("priority", "p1"))
			Expect(project).To(HaveKeyWithValue("vcs_url", "https://gitlab.example/x/y.git"))

			By("and it carried a request id, as every write does")
			sent := last[*skiftv1.CreateProjectRequest](s)
			Expect(sent.GetRequestId()).NotTo(BeEmpty())
			Expect(sent.GetSlug()).To(Equal("platform"))
			Expect(sent.GetPriority()).To(Equal(skiftv1.Priority_PRIORITY_P1))
			Expect(sent.GetVcsUrl()).To(Equal("https://gitlab.example/x/y.git"))

			By("and a request id given by the caller is the one sent")
			res = m.call("project_create", map[string]any{"title": "Infra", "request_id": "01JREQUEST00000000000000000"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.CreateProjectRequest](s).GetRequestId()).To(Equal("01JREQUEST00000000000000000"))

			By("and the slug is derived from the title when none is given")
			Expect(last[*skiftv1.CreateProjectRequest](s).GetSlug()).To(BeEmpty())
			Expect(res.decode()["project"]).To(HaveKeyWithValue("slug", "derived"))

			By("and a call with no title is refused")
			res = m.call("project_create", map[string]any{"slug": "nameless"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("title is required"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("Scenario: the instructions send an agent with no project to project_list", func() {
			By("given a server with no current project configured")
			m := startMCP("--socket", socket)

			By("when the client initializes")
			res := m.initialize()

			By("then the instructions say there is none and name project_list")
			instructions := res["instructions"].(string)
			Expect(instructions).To(ContainSubstring("Current project: (none"))
			Expect(instructions).To(ContainSubstring("project_list"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("the server starts, advertises its tools, and shuts down on EOF", func() {
		It("answers initialize with its identity and the tools capability", func() {
			m := startMCP("--socket", socket)
			res := m.initialize()
			Expect(res).To(HaveKeyWithValue("protocolVersion", "2025-06-18"))
			Expect(res["serverInfo"]).To(HaveKeyWithValue("name", "skift"))
			Expect(res["capabilities"]).To(HaveKey("tools"))
			Expect(res["instructions"]).To(ContainSubstring("#7"))
			Expect(m.send("ping", nil)).To(BeEmpty())
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("advertises every tool the work order names, each with an input schema", func() {
			m := startMCP("--socket", socket)
			m.initialize()
			tools := m.tools()
			Expect(tools).To(HaveLen(19))
			for _, name := range []string{"search", "show_node", "inputs", "node_list", "explain", "apply_patch", "ready", "claim", "heartbeat", "release", "complete", "comment", "hold", "focus", "project_list", "project_show", "project_create", "session", "updates"} {
				Expect(tools).To(HaveKey(name))
				Expect(tools[name]["description"]).NotTo(BeEmpty())
				Expect(tools[name]["inputSchema"]).To(HaveKeyWithValue("type", "object"))
			}
			Expect(tools["show_node"]["inputSchema"].(map[string]any)["required"]).To(ConsistOf("ref"))
		})

		It("shuts down cleanly on EOF with nothing but protocol messages on stdout", func() {
			m := startMCP("--socket", socket)
			m.initialize()
			Expect(m.closeStdin()).To(Equal(0))
			Expect(m.stderr.String()).To(ContainSubstring("stdin closed"))
			Expect(m.stderr.String()).NotTo(ContainSubstring("released lease"), "nothing was held")
		})

		It("keeps working without an initialize, for a client that skips it", func() {
			m := startMCP("--socket", socket)
			Expect(m.tools()).To(HaveKey("ready"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("tool inputs use the same reference syntax as the CLI", func() {
		It("sends a qualified reference as written and resolves a bare one in the current project", func() {
			s.newNode("Referenced")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			res := m.call("show_node", map[string]any{"ref": "acme/platform#1"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.GetNodeRequest](s).GetNode()).To(Equal("acme/platform#1"))

			res = m.call("show_node", map[string]any{"ref": "#1"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.GetNodeRequest](s).GetNode()).To(Equal("#1"))
			Expect(last[*skiftv1.GetNodeRequest](s).GetProject()).To(Equal("platform"))

			res = m.call("show_node", map[string]any{"ref": "1"})
			Expect(res.isError).To(BeFalse(), "a bare number is accepted as #number: %s", res.text)
			Expect(last[*skiftv1.GetNodeRequest](s).GetNode()).To(Equal("#1"))

			Expect(m.closeStdin()).To(Equal(0))
		})

		It("rejects a malformed reference the way the CLI does", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()
			res := m.call("explain", map[string]any{"ref": "seven"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring(client.ErrBadNodeRef.Error()))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("needs a project for a bare reference and says how to give one", func() {
			m := startMCP("--socket", socket)
			m.initialize()
			res := m.call("show_node", map[string]any{"ref": "#1"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("slug#number"))

			By("a qualified reference needs no configured project")
			s.newNode("Qualified")
			res = m.call("complete", map[string]any{"ref": "platform#1", "result": "done"})
			Expect(res.isError).To(BeFalse(), res.text)
			sent := last[*skiftv1.ApplyPatchRequest](s)
			Expect(sent.GetProject()).To(Equal("platform"))
			Expect(sent.GetOps()[0].GetCompleteNode().GetNode()).To(Equal("platform#1"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("applies a patch with aliases exactly as skift patch apply does", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()
			res := m.call("apply_patch", map[string]any{"ops": []any{
				map[string]any{"create_node": map[string]any{"alias": "spike", "title": "Spike"}},
				map[string]any{"create_node": map[string]any{"alias": "impl", "title": "Implement", "blocked_by": []string{"spike"}}},
				map[string]any{"add_edge": map[string]any{"from": "spike", "to": "impl"}},
			}})
			Expect(res.isError).To(BeFalse(), res.text)
			out := res.decode()
			Expect(out["nodes"]).To(HaveLen(2))
			Expect(out["aliases"]).To(HaveKeyWithValue("spike", "platform#1"))
			sent := last[*skiftv1.ApplyPatchRequest](s)
			Expect(sent.GetRequestId()).NotTo(BeEmpty(), "a request id is minted")
			Expect(sent.GetOps()[2].GetAddEdge().GetFrom()).To(Equal("spike"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("errors return as tool errors with actionable text", func() {
		It("relays the service's error with its code and what to do next", func() {
			s.newNode("Stale")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()
			res := m.call("complete", map[string]any{"ref": "#1", "result": "done", "lease_id": expiredLease})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("failed_precondition"))
			Expect(res.text).To(ContainSubstring("claimed again"))
			Expect(res.text).NotTo(ContainSubstring("goroutine"))
			Expect(res.text).NotTo(ContainSubstring(".go:"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("names a bad argument rather than ignoring it", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			res := m.call("ready", map[string]any{"min_priority": "urgent"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring(`min_priority: "urgent" is not one of p0, p1, p2, p3, p4`))

			res = m.call("ready", map[string]any{"priority": "p1"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring(`unknown field "priority"`))
			Expect(res.text).To(ContainSubstring("fields are"))
			Expect(res.text).To(ContainSubstring("min_priority"))

			res = m.call("release", map[string]any{"lease_id": "01JX", "reason": "bored"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("reason"))

			res = m.call("release", map[string]any{"reason": "gate"})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("holds no lease"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("teaches a patch the legal values and the legal fields", func() {
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()

			res := m.call("apply_patch", map[string]any{"ops": []any{
				map[string]any{"create_node": map[string]any{"title": "First"}},
				map[string]any{"create_node": map[string]any{"title": "Second", "priority": "urgent"}},
			}})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("ops[1]"))
			legal := strings.Join(codec.EnumNames(skiftv1.Priority(0).Descriptor()), ", ")
			Expect(legal).NotTo(BeEmpty())
			Expect(res.text).To(ContainSubstring(`"urgent" is not one of ` + legal))

			res = m.call("apply_patch", map[string]any{"ops": []any{
				map[string]any{"update_node": map[string]any{"ref": "#1"}},
			}})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("ops[0].update_node"))
			Expect(res.text).To(ContainSubstring(`unknown field "ref"`))
			Expect(res.text).To(ContainSubstring("node"))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("answers an unknown tool and an unknown method as protocol errors", func() {
			m := startMCP("--socket", socket)
			m.initialize()
			res := m.send("tools/call", map[string]any{"name": "teleport", "arguments": map[string]any{}})
			Expect(res["error"]).To(HaveKeyWithValue("message", ContainSubstring("unknown tool")))
			res = m.send("resources/list", nil)
			Expect(res["error"]).To(HaveKeyWithValue("code", BeNumerically("==", -32601)))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("the lease lifetime is tied to the process", func() {
		It("heartbeats a claimed lease in the background and uses it by default", func() {
			s.newNode("Kept alive")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()
			res := m.call("claim", map[string]any{"ttl": "900ms"})
			Expect(res.isError).To(BeFalse(), res.text)
			leaseID := res.decode()["lease"].(map[string]any)["id"].(string)

			By("the lease outlives its TTL because the server renews it")
			Eventually(func() *skiftv1.HeartbeatRequest {
				s.mu.Lock()
				defer s.mu.Unlock()
				for i := len(s.requests) - 1; i >= 0; i-- {
					if hb, ok := s.requests[i].(*skiftv1.HeartbeatRequest); ok {
						return hb
					}
				}
				return nil
			}, 5*time.Second).ShouldNot(BeNil())
			Expect(last[*skiftv1.HeartbeatRequest](s).GetLeaseId()).To(Equal(leaseID))
			Consistently(func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.expire()
				return s.nodes[0].GetClaimed()
			}, 2*time.Second, 100*time.Millisecond).Should(BeTrue(), "the node stayed claimed past the TTL")

			By("a comment on the node carries the held lease without being told")
			res = m.call("comment", map[string]any{"ref": "#1", "body": "progress"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.ApplyPatchRequest](s).GetLeaseId()).To(Equal(leaseID))

			By("completing the node ends the lease, so shutdown releases nothing")
			res = m.call("complete", map[string]any{"ref": "#1", "result": "done"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(last[*skiftv1.ApplyPatchRequest](s).GetLeaseId()).To(Equal(leaseID))
			Expect(m.closeStdin()).To(Equal(0))
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, req := range s.requests {
				Expect(req).NotTo(BeAssignableToTypeOf(&skiftv1.ReleaseRequest{}))
			}
		})

		It("an explicit release ends the lease and shutdown does not release it again", func() {
			s.newNode("Gated")
			m := startMCP("--socket", socket, "--project", "platform")
			m.initialize()
			Expect(m.call("claim", map[string]any{}).isError).To(BeFalse())
			res := m.call("release", map[string]any{"reason": "gate", "detail": "needs a person"})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(res.decode()["lease"]).To(HaveKeyWithValue("release_reason", "gate"))
			Expect(m.closeStdin()).To(Equal(0))
			s.mu.Lock()
			defer s.mu.Unlock()
			releases := 0
			for _, req := range s.requests {
				if _, ok := req.(*skiftv1.ReleaseRequest); ok {
					releases++
				}
			}
			Expect(releases).To(Equal(1))
		})
	})

	Describe("transport is configurable", func() {
		It("reaches a service at a network address given with --address", func() {
			By("given the stub served over HTTP, as a tailnet address is")
			server := connect.NewServer()
			skiftv1connect.RegisterGraphServiceHandler(server, s)
			skiftv1connect.RegisterWorkServiceHandler(server, s)
			mux := http.NewServeMux()
			connecthttp.Mount(mux, server)
			ts := httptest.NewServer(mux)
			DeferCleanup(ts.Close)
			s.newNode("Remote work")

			m := startMCP("--address", ts.URL, "--project", "platform")
			m.initialize()
			res := m.call("ready", map[string]any{})
			Expect(res.isError).To(BeFalse(), res.text)
			Expect(res.decode()["nodes"]).To(HaveLen(1))
			Expect(m.stderr.String()).To(ContainSubstring(`transport=http`))
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("reads the address from the environment", func() {
			GinkgoT().Setenv(client.EnvAddress, "http://127.0.0.1:1")
			m := startMCP("--project", "platform")
			m.initialize()
			res := m.call("ready", map[string]any{})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("127.0.0.1:1"))
			Expect(res.text).To(ContainSubstring("could not be reached"))
			Expect(m.closeStdin()).To(Equal(0))
		})

	})

	Describe("Scenario: A server whose configuration does not load tells the agent how to diagnose it", func() {
		It("A server whose configuration does not load tells the agent how to diagnose it", func() {
			By("given an address that is not a URL")
			m := startMCP("--address", "skift.tail1234.ts.net")

			By("when the client initializes, lists the tools and calls one")
			init := m.initialize()
			tools := m.tools()
			res := m.call("ready", map[string]any{})

			By("then the server is up, its instructions and the tool's error carry the cause, and both name skift doctor")
			Expect(init["instructions"]).To(ContainSubstring("must be an http or https URL"))
			Expect(init["instructions"]).To(ContainSubstring("skift doctor"))
			Expect(tools).To(HaveKey("ready"), "the tools are listed, so the harness shows the server as connected")
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("must be an http or https URL"))
			Expect(res.text).To(ContainSubstring("skift doctor"))
			Expect(m.stderr.String()).To(ContainSubstring("must be an http or https URL"), "the harness's log carries it too")
			Expect(m.closeStdin()).To(Equal(0))
		})

		It("reports a config file that does not parse the same way", func() {
			path := filepath.Join(GinkgoT().TempDir(), "config.json")
			Expect(os.WriteFile(path, []byte(`{"address": `), 0o600)).To(Succeed())
			m := startMCP("--config", path)
			m.initialize()
			res := m.call("project_list", map[string]any{})
			Expect(res.isError).To(BeTrue())
			Expect(res.text).To(ContainSubstring("parse config"))
			Expect(res.text).To(ContainSubstring("skift doctor"))
			Expect(m.closeStdin()).To(Equal(0))
		})
	})

	Describe("as a process", func() {
		var binary string

		BeforeEach(func() {
			var err error
			binary, err = gexec.Build("github.com/steading-ai/skift/cmd/skift")
			Expect(err).NotTo(HaveOccurred())
		})

		// startProcess runs the built binary as a harness would.
		startProcess := func(args ...string) (*mcpSession, *exec.Cmd) {
			GinkgoHelper()
			cmd := exec.Command(binary, append(args, "mcp")...)
			cmd.Env = append(os.Environ(), "SKIFT_CONFIG=", "SKIFT_ADDRESS=", "SKIFT_SOCKET=", "SKIFT_PROJECT=")
			stdin, err := cmd.StdinPipe()
			Expect(err).NotTo(HaveOccurred())
			stdout, err := cmd.StdoutPipe()
			Expect(err).NotTo(HaveOccurred())
			stderr := &bytes.Buffer{}
			cmd.Stderr = io.MultiWriter(stderr, GinkgoWriter)
			Expect(cmd.Start()).To(Succeed())
			exit := make(chan int, 1)
			go func() {
				defer GinkgoRecover()
				err := cmd.Wait()
				var exitErr *exec.ExitError
				switch {
				case err == nil:
					exit <- 0
				case errors.As(err, &exitErr):
					exit <- exitErr.ExitCode()
				default:
					Fail("wait: " + err.Error())
				}
			}()
			DeferCleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
				}
			})
			return newMCPSession(stdin, stdout, stderr, exit), cmd
		}

		Describe("Scenario: A hard kill does not strand work", func() {
			It("A hard kill does not strand work", func() {
				By("given a claimed node")
				s.newNode("Stranded?")
				m, cmd := startProcess("--socket", socket, "--project", "platform")
				m.initialize()
				res := m.call("claim", map[string]any{"ttl": "500ms"})
				Expect(res.isError).To(BeFalse(), res.text)
				Expect(s.nodes[0].GetClaimed()).To(BeTrue())

				By("when the MCP process is killed without cleanup")
				Expect(cmd.Process.Kill()).To(Succeed())
				var code int
				Eventually(m.exit, 10*time.Second).Should(Receive(&code))
				Expect(code).NotTo(BeZero())

				By("then the lease expires and the node returns to the ready set")
				Eventually(func() []string {
					stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
					Expect(cli.Run([]string{"--socket", socket, "-p", "platform", "ready"}, strings.NewReader(""), stdout, stderr)).To(Equal(0), stderr.String())
					var res map[string]any
					Expect(json.Unmarshal(stdout.Bytes(), &res)).To(Succeed())
					nodes, _ := res["nodes"].([]any)
					titles := make([]string, 0, len(nodes))
					for _, n := range nodes {
						titles = append(titles, n.(map[string]any)["title"].(string))
					}
					return titles
				}, 5*time.Second, 50*time.Millisecond).Should(ConsistOf("Stranded?"))
				s.mu.Lock()
				defer s.mu.Unlock()
				for _, req := range s.requests {
					Expect(req).NotTo(BeAssignableToTypeOf(&skiftv1.ReleaseRequest{}), "nothing released it; it expired")
				}
			})
		})

		It("releases a held lease on SIGTERM", func() {
			s.newNode("Interrupted")
			m, cmd := startProcess("--socket", socket, "--project", "platform")
			m.initialize()
			res := m.call("claim", map[string]any{})
			Expect(res.isError).To(BeFalse(), res.text)
			leaseID := res.decode()["lease"].(map[string]any)["id"].(string)

			Expect(cmd.Process.Signal(syscall.SIGTERM)).To(Succeed())
			var code int
			Eventually(m.exit, 10*time.Second).Should(Receive(&code))
			Expect(code).To(BeZero(), m.stderr.String())

			released := last[*skiftv1.ReleaseRequest](s)
			Expect(released.GetLeaseId()).To(Equal(leaseID))
			Expect(released.GetReason()).To(Equal(skiftv1.ReleaseReason_RELEASE_REASON_CRASH))
			Expect(released.GetDetail()).To(ContainSubstring("signal received"))
			Expect(strings.TrimSpace(m.stderr.String())).NotTo(BeEmpty())
		})
	})
})

// requestEnums maps the name of every enum-valued field of a skift.v1
// request message to the enum it takes, which is what a tool argument of
// that name has to declare.
func requestEnums() map[string]protoreflect.EnumDescriptor {
	out := map[string]protoreflect.EnumDescriptor{}
	free := map[string]bool{}
	for _, file := range []protoreflect.FileDescriptor{
		skiftv1.File_skift_v1_skift_proto,
		skiftv1.File_skift_v1_service_proto,
	} {
		for i := range file.Messages().Len() {
			message := file.Messages().Get(i)
			if !strings.HasSuffix(string(message.Name()), "Request") {
				continue
			}
			for j := range message.Fields().Len() {
				field := message.Fields().Get(j)
				if field.Kind() == protoreflect.EnumKind {
					out[string(field.Name())] = field.Enum()
					continue
				}
				free[string(field.Name())] = true
			}
		}
	}
	// A name that is an enum on one request and free text on another says
	// nothing about a tool argument that carries it: "reason" is a
	// release reason from a vocabulary and a hold's free-text
	// explanation. Ambiguous names are checked per tool instead.
	for name := range free {
		delete(out, name)
	}
	return out
}

// cliJSON runs one skift command against the stub's socket and returns its
// JSON output, so a spec can hold an MCP answer against the CLI's.
func cliJSON(socket string, args ...string) map[string]any {
	GinkgoHelper()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	Expect(cli.Run(append([]string{"--socket", socket}, args...), strings.NewReader(""), stdout, stderr)).To(Equal(0), stderr.String())
	var out map[string]any
	Expect(json.Unmarshal(stdout.Bytes(), &out)).To(Succeed(), stdout.String())
	return out
}
