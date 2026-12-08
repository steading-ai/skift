package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/mcptools"
)

func (s *mcpServer) toolset() []*mcpTool {
	projects, err := s.app.currentProjects()
	execution := mcptools.Execution{Projects: projects,
		Harness: s.harness, AgentRef: s.agentRef, SessionRef: s.sessionRef, Leases: stdioLeaseHooks{s},
	}
	if s.app.client != nil {
		execution.Graph, execution.Work = s.app.client.Graph, s.app.client.Work
		if s.watch != nil {
			execution.Graph, execution.Work = ownGraph{execution.Graph, s.watch}, ownWork{execution.Work, s.watch}
		}
	}
	tools := mcptools.New(execution)
	out := make([]*mcpTool, 0, len(tools))
	for _, t := range tools {
		description := t.Description
		if t.Name == "heartbeat" {
			description = `Renew a lease claimed elsewhere, or change a TTL; this session's leases
renew themselves. A failed renewal means the lease is gone: claim again.`
		}
		if t.Name == "claim" {
			// The server's instructions already say how a lease claimed
			// here lives and ends, so the native HTTP paragraph goes.
			description = strings.ReplaceAll(description, "\n\nNative HTTP callers heartbeat before expiry and explicitly release or complete\nwith lease_id; response end or disconnect does not renew or release. skift mcp stdio renews\nits claims in the background and attempts release on EOF or handled signal;\na hard kill leaves expiry. Holder writes may renew live leases.", "")
		}
		out = append(out, &mcpTool{name: t.Name, description: description, schema: t.InputSchema,
			invoke: func(ctx context.Context, args json.RawMessage) mcptools.Result {
				if s.unconfigured != nil {
					return mcptools.Result{IsError: true, Content: []mcptools.Content{{Type: "text", Text: s.unconfiguredText()}}}
				}
				if err != nil {
					return mcptools.Result{IsError: true, Content: []mcptools.Content{{Type: "text", Text: toolErrorText(t.Name, err)}}}
				}
				return t.Invoke(ctx, args)
			},
		})
	}
	return append(out, s.sessionTool(), s.updatesTool())
}

// sessionTool reports the leases this process holds. It is stdio-only:
// a native HTTP MCP request has no session and holds nothing. The plugin's
// SessionStart hook calls it after a compaction, whose summary can lose
// the claim, so its text is what the agent reads then: one line per
// lease, and nothing at all when there is none, so the hook adds nothing.
func (s *mcpServer) sessionTool() *mcpTool {
	return &mcpTool{
		name:        "session",
		description: `The leases this session holds, with node and title. Reads local state only.`,
		schema:      hookEventSchema(),
		invoke: func(_ context.Context, raw json.RawMessage) mcptools.Result {
			return hookResult("session", raw, s.sessionText())
		},
	}
}

// hookEventSchema is the input of a tool a hook calls: an optional
// hook_event, which the hook fills in from its own input.
func hookEventSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"hook_event": map[string]any{"type": "string", "description": "Set by a hook: wrap the text as that event's additionalContext."},
		},
		"additionalProperties": false,
	}
}

// hookResult is text as a tool a hook calls answers with it. Claude Code
// takes an mcp_tool hook's answer into the agent's context only as a
// hook output object carrying additionalContext, not as plain text, so a
// call naming its hook_event gets that object; a call without one, the
// model's own, gets the text. Empty text is no content either way, so the
// hook adds nothing.
func hookResult(tool string, raw json.RawMessage, text string) mcptools.Result {
	var args struct {
		HookEvent string `json:"hook_event"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return mcptools.Result{IsError: true, Content: textContent(tool + ": " + err.Error())}
		}
	}
	if text == "" || args.HookEvent == "" {
		return mcptools.Result{Content: textContent(text)}
	}
	wrapped, err := json.Marshal(map[string]any{
		"hookSpecificOutput": map[string]string{"hookEventName": args.HookEvent, "additionalContext": text},
	})
	if err != nil {
		return mcptools.Result{IsError: true, Content: textContent(tool + ": " + err.Error())}
	}
	return mcptools.Result{Content: textContent(string(wrapped))}
}

// sessionText is one line per held lease, ordered by node reference.
func (s *mcpServer) sessionText() string {
	held := s.heldLeases()
	slices.SortFunc(held, func(a, b *leaseHold) int { return strings.Compare(a.ref, b.ref) })
	lines := make([]string, 0, len(held))
	for _, h := range held {
		lines = append(lines, fmt.Sprintf("skift: this session holds lease %s on %s %q.", h.id, h.ref, h.title))
	}
	return strings.Join(lines, "\n")
}

// textContent is a tool result's content: one text part, or none for
// empty text, so a hook reading it adds nothing to the context.
func textContent(text string) []mcptools.Content {
	if text == "" {
		return []mcptools.Content{}
	}
	return []mcptools.Content{{Type: "text", Text: text}}
}

type stdioLeaseHooks struct{ server *mcpServer }

func (h stdioLeaseHooks) Hold(l *skiftv1.Lease, n *skiftv1.Node) { h.server.hold(l, n) }
func (h stdioLeaseHooks) Forget(id string)                       { h.server.forget(id) }
func (h stdioLeaseHooks) HeldLeases() []mcptools.HeldLease {
	held := h.server.heldLeases()
	out := make([]mcptools.HeldLease, 0, len(held))
	for _, l := range held {
		out = append(out, mcptools.HeldLease{ID: l.id, Ref: l.ref})
	}
	return out
}
