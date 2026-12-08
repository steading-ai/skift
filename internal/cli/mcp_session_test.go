package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/client"
)

// pluginHooks is the Claude Code plugin's hooks file, in the shape
// Claude Code reads: event name to matcher groups, each with its hooks.
type pluginHooks struct {
	Hooks map[string][]struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string            `json:"type"`
			Server  string            `json:"server"`
			Tool    string            `json:"tool"`
			Input   map[string]string `json:"input"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Timeout int               `json:"timeout"`
		} `json:"hooks"`
	} `json:"hooks"`
}

func readPluginHooks() pluginHooks {
	GinkgoHelper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "plugin", "skift", "hooks", "hooks.json"))
	Expect(err).NotTo(HaveOccurred())
	var h pluginHooks
	Expect(json.Unmarshal(raw, &h)).To(Succeed())
	return h
}

// texts is the text of every content part of a tool result, which may
// have none.
func texts(res map[string]any) []string {
	GinkgoHelper()
	Expect(res).NotTo(HaveKey("error"))
	content, _ := res["content"].([]any)
	out := []string{}
	for _, c := range content {
		out = append(out, c.(map[string]any)["text"].(string))
	}
	return out
}

// callTexts calls a tool and returns the text of its result's content.
func callTexts(m *mcpSession, tool string, args map[string]any) []string {
	GinkgoHelper()
	return texts(m.send("tools/call", map[string]any{"name": tool, "arguments": args}))
}

// hookContext decodes a tool's answer to a hook: the event it names and
// the text it hands the agent.
func hookContext(raw string) (event, context string) {
	GinkgoHelper()
	var out struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	Expect(json.Unmarshal([]byte(raw), &out)).To(Succeed(), raw)
	return out.HookSpecificOutput.HookEventName, out.HookSpecificOutput.AdditionalContext
}

// claimLease claims a node and returns the lease id.
func claimLease(m *mcpSession) string {
	GinkgoHelper()
	res := m.call("claim", map[string]any{})
	Expect(res.isError).To(BeFalse(), res.text)
	return res.decode()["lease"].(map[string]any)["id"].(string)
}

var _ = Describe("skift mcp session", Label("unit"), func() {
	var (
		s      *stub
		socket string
	)

	BeforeEach(func() {
		for _, k := range []string{client.EnvConfig, client.EnvSocket, client.EnvAddress, client.EnvProject} {
			GinkgoT().Setenv(k, "")
		}
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		s = newStub()
		socket = serve(s)
	})

	It("Scenario: The agent is reminded of its lease after compaction", func() {
		By("given a session that has claimed two nodes")
		s.newNode("Wire the hooks")
		s.newNode("Write the specs")
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		firstLease, secondLease := claimLease(m), claimLease(m)

		By("when the session tool is called, as the compaction hook does")
		lines := callTexts(m, "session", map[string]any{})

		By("then it names each lease, its node and the node's title, one line each")
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).To(Equal(
			"skift: this session holds lease " + firstLease + ` on platform#1 "Wire the hooks".` + "\n" +
				"skift: this session holds lease " + secondLease + ` on platform#2 "Write the specs".`))

		By("and a lease the session releases is no longer listed")
		released := m.call("release", map[string]any{"lease_id": firstLease, "reason": "preempted"})
		Expect(released.isError).To(BeFalse(), released.text)
		lines = callTexts(m, "session", map[string]any{})
		Expect(lines).To(HaveLen(1))
		Expect(lines[0]).NotTo(ContainSubstring(firstLease))
		Expect(lines[0]).To(ContainSubstring(secondLease))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("answers the compaction hook as additionalContext", func() {
		s.newNode("Wire the hooks")
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		claimLease(m)

		lines := callTexts(m, "session", map[string]any{"hook_event": "SessionStart"})
		Expect(lines).To(HaveLen(1))
		event, context := hookContext(lines[0])
		Expect(event).To(Equal("SessionStart"))
		Expect(context).To(ContainSubstring(`on platform#1 "Wire the hooks".`))
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("Scenario: A session holding nothing is told nothing", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		for _, args := range []map[string]any{{}, {"hook_event": "SessionStart"}} {
			res := m.send("tools/call", map[string]any{"name": "session", "arguments": args})
			Expect(res).NotTo(HaveKeyWithValue("isError", true))
			Expect(texts(res)).To(BeEmpty())
		}
		Expect(m.closeStdin()).To(Equal(0), m.stderr.String())
	})

	It("is what the plugin's compaction hook calls", func() {
		m := startMCP("--socket", socket, "--project", "platform")
		m.initialize()
		tools := m.tools()
		Expect(m.closeStdin()).To(Equal(0))

		groups := readPluginHooks().Hooks["SessionStart"]
		var found bool
		for _, g := range groups {
			if g.Matcher != "compact" {
				continue
			}
			for _, h := range g.Hooks {
				Expect(h.Type).To(Equal("mcp_tool"))
				Expect(h.Server).To(Equal("plugin:skift:skift"), "a plugin-bundled server is named plugin:<plugin>:<server>")
				Expect(tools).To(HaveKey(h.Tool), "the hook calls a tool the stdio server does not offer")
				Expect(h.Input).To(Equal(map[string]string{"hook_event": "${hook_event_name}"}),
					"Claude Code reads an mcp_tool hook's answer into context only as additionalContext, which the tool wraps for the event it is named")
				found = found || h.Tool == "session"
			}
		}
		Expect(found).To(BeTrue(), "no SessionStart hook with matcher compact calls the session tool")
	})
})
