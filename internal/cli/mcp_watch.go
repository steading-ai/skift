package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"
	"github.com/steading-ai/skift/internal/mcptools"
)

// The stdio server tells its agent what changed under the work it holds:
// a comment on its node, an edit to the epic above it, its node dropped.
// While it holds a lease it reads the change stream, keeps a one-line
// summary of each event on a watched node, and hands them over through
// the updates tool, which the plugin's PostToolUse hook calls after every
// tool call. See skift#90 and the Change stream section of
// docs/domain-model.md.
//
// Readiness is never reported: it is derived, and no event says a node
// became ready.

const (
	// updatesBound is how many summaries wait between two calls of the
	// updates tool; beyond it they are counted rather than kept.
	updatesBound = 20
	// ownRequestsBound is how many of this process's own request ids are
	// remembered to recognise the events they caused.
	ownRequestsBound = 512
	// watchRetryMax caps the wait before reopening a broken stream.
	watchRetryMax = 30 * time.Second
	// commentExcerpt is how much of a comment a summary quotes.
	commentExcerpt = 120
	// maxAncestors bounds the parent chain read above a held node.
	maxAncestors = 16
)

// watchedOps are the operations worth telling an agent about. Claims,
// heartbeats, artifacts and node creation are left out: they are the
// ordinary traffic of work, not news about it.
var watchedOps = []string{
	"update_node", "drop_node", "complete_node", "reopen_node",
	"add_edge", "remove_edge", "add_comment", "edit_comment",
	"hold_node", "unhold_node", "release_lease", "expire_lease",
}

// watchedNode is why a node is watched: held itself, or related to a held
// node.
type watchedNode struct {
	// label names the node in a summary: its reference, and for a node
	// that is not held, how it relates to the one that is.
	label string
}

// heldNode is a node this process holds a lease on.
type heldNode struct {
	id, ref, projectID string
}

// watcher follows the change stream for the nodes this process holds.
type watcher struct {
	events skiftv1connect.EventServiceClient
	graph  skiftv1connect.GraphServiceClient
	log    interface {
		Warn(string, ...any)
	}

	mu      sync.Mutex
	held    map[string]heldNode // by lease id
	watched map[string]watchedNode
	pending []string
	dropped int
	own     []string
	ownSet  map[string]bool
	cancel  context.CancelFunc
	cursor  string

	// recompute serialises recomputing the watched set.
	recompute sync.Mutex
	// loops counts running stream loops, for shutdown to wait on.
	loops sync.WaitGroup
}

func newWatcher(events skiftv1connect.EventServiceClient, graph skiftv1connect.GraphServiceClient, log interface{ Warn(string, ...any) }) *watcher {
	return &watcher{
		events: events, graph: graph, log: log,
		held: map[string]heldNode{}, watched: map[string]watchedNode{}, ownSet: map[string]bool{},
	}
}

// ownRequest records a request id this process sent, so the events it
// caused are not reported back to the agent that caused them.
func (w *watcher) ownRequest(id string) {
	if w == nil {
		return
	}
	if id == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ownSet[id] {
		return
	}
	w.own = append(w.own, id)
	w.ownSet[id] = true
	if len(w.own) > ownRequestsBound {
		delete(w.ownSet, w.own[0])
		w.own = w.own[1:]
	}
}

// track starts watching a node this process now holds, opening the
// stream if it is the first.
func (w *watcher) track(leaseID string, n *skiftv1.Node) {
	if w == nil {
		return
	}
	h := heldNode{id: n.GetId(), ref: n.GetReference(), projectID: n.GetProjectId()}
	w.mu.Lock()
	w.held[leaseID] = h
	// The held node itself is watched at once; its relations follow when
	// the recompute below has listed them.
	w.watched[h.id] = watchedNode{label: h.ref}
	start := w.cancel == nil
	var ctx context.Context
	if start {
		ctx, w.cancel = context.WithCancel(context.Background())
		w.cursor = ""
	}
	w.mu.Unlock()
	if start {
		w.loops.Add(1)
		go func() {
			defer w.loops.Done()
			w.follow(ctx)
		}()
	}
	go w.refresh(context.Background())
}

// untrack stops watching a lease's node, and closes the stream with the
// last one. Summaries already waiting stay for the next updates call.
func (w *watcher) untrack(leaseID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if _, ok := w.held[leaseID]; !ok {
		w.mu.Unlock()
		return
	}
	delete(w.held, leaseID)
	var stop context.CancelFunc
	if len(w.held) == 0 {
		stop, w.cancel = w.cancel, nil
		w.watched = map[string]watchedNode{}
	}
	w.mu.Unlock()
	if stop != nil {
		stop()
		return
	}
	go w.refresh(context.Background())
}

// wait blocks until every stream loop has ended.
func (w *watcher) wait() {
	if w != nil {
		w.loops.Wait()
	}
}

// refresh recomputes the watched set from the graph: each held node, its
// ancestors by parent, and the nodes that block it.
func (w *watcher) refresh(ctx context.Context) {
	w.recompute.Lock()
	defer w.recompute.Unlock()
	w.mu.Lock()
	held := make([]heldNode, 0, len(w.held))
	for _, h := range w.held {
		held = append(held, h)
	}
	w.mu.Unlock()

	watched := map[string]watchedNode{}
	listed := map[string]map[string]*skiftv1.Node{} // project id to its nodes by id
	for _, h := range held {
		watched[h.id] = watchedNode{label: h.ref}
	}
	for _, h := range held {
		nodes, ok := listed[h.projectID]
		if !ok {
			var err error
			nodes, err = w.listProject(ctx, h.projectID)
			if err != nil {
				w.log.Warn("list the held node's project to name its relations", "node", h.ref, "error", err)
			}
			listed[h.projectID] = nodes
		}
		// Only the full view carries a node's parent, and a reference
		// cannot name a node by id, so the chain is read one ancestor at
		// a time, each id named through the listing.
		res, err := w.graph.GetNode(ctx, &skiftv1.GetNodeRequest{Node: h.ref, View: skiftv1.View_VIEW_FULL})
		if err != nil {
			w.log.Warn("read the held node to watch its parent and blockers", "node", h.ref, "error", err)
			continue
		}
		for _, e := range res.GetEdges() {
			if e.GetTo() != h.id || e.GetKind() != skiftv1.EdgeKind_EDGE_KIND_BLOCKS {
				continue
			}
			if _, seen := watched[e.GetFrom()]; !seen {
				watched[e.GetFrom()] = watchedNode{label: relatedLabel(nodes[e.GetFrom()], "blocker", h.ref)}
			}
		}
		relation := "parent"
		for id, depth := res.GetNode().GetParentId(), 0; id != "" && depth < maxAncestors; depth++ {
			if _, seen := watched[id]; seen {
				break
			}
			ancestor := nodes[id]
			watched[id] = watchedNode{label: relatedLabel(ancestor, relation, h.ref)}
			relation = "ancestor"
			if ancestor.GetReference() == "" {
				break
			}
			up, err := w.graph.GetNode(ctx, &skiftv1.GetNodeRequest{Node: ancestor.GetReference(), View: skiftv1.View_VIEW_FULL})
			if err != nil {
				w.log.Warn("read an ancestor of the held node", "node", ancestor.GetReference(), "error", err)
				break
			}
			id = up.GetNode().GetParentId()
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	// A lease that ended while the graph was read is not watched.
	for _, h := range w.held {
		watched[h.id] = watchedNode{label: h.ref}
	}
	if len(w.held) == 0 {
		watched = map[string]watchedNode{}
	}
	w.watched = watched
}

// listProject reads every node of a project, by id: the summary view
// carries the id and the reference, which is how an id from an edge or a
// parent becomes a reference.
func (w *watcher) listProject(ctx context.Context, projectID string) (map[string]*skiftv1.Node, error) {
	out := map[string]*skiftv1.Node{}
	var projects []string
	if projectID != "" {
		projects = []string{projectID}
	}
	token := ""
	for {
		res, err := w.graph.ListNodes(ctx, &skiftv1.ListNodesRequest{
			Filter: &skiftv1.NodeFilter{Projects: projects}, View: skiftv1.View_VIEW_SUMMARY, PageToken: token,
		})
		if err != nil {
			return out, err
		}
		for _, n := range res.GetNodes() {
			out[n.GetId()] = n
		}
		if res.GetNextPageToken() == "" || res.GetNextPageToken() == token {
			return out, nil
		}
		token = res.GetNextPageToken()
	}
}

// relatedLabel names a node by how it relates to a held one.
func relatedLabel(n *skiftv1.Node, relation, heldRef string) string {
	if ref := n.GetReference(); ref != "" {
		return fmt.Sprintf("%s (%s of %s)", ref, relation, heldRef)
	}
	return fmt.Sprintf("a %s of %s", relation, heldRef)
}

// follow reads the change stream until ctx ends, reopening it from its
// cursor when it breaks.
func (w *watcher) follow(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		w.mu.Lock()
		cursor := w.cursor
		w.mu.Unlock()
		err := w.read(ctx, cursor)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			w.log.Warn("change stream broke; reopening it", "error", err, "retry_in", backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, watchRetryMax)
	}
}

// read consumes one stream until it ends.
func (w *watcher) read(ctx context.Context, cursor string) error {
	stream, err := w.events.WatchEvents(ctx, &skiftv1.WatchEventsRequest{Cursor: cursor, Ops: watchedOps})
	if err != nil {
		return err
	}
	defer stream.Close() //nolint:errcheck // the stream ends with the read
	for {
		res, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		w.mu.Lock()
		if res.GetCursor() != "" {
			w.cursor = res.GetCursor()
		}
		w.mu.Unlock()
		if ev := res.GetEvent(); ev != nil {
			w.observe(ctx, ev)
		}
	}
}

// observe summarises one event when it is news about a watched node.
func (w *watcher) observe(ctx context.Context, ev *skiftv1.Event) {
	w.mu.Lock()
	node, watched := w.watched[ev.GetNodeId()]
	own := w.ownSet[ev.GetRequestId()]
	w.mu.Unlock()
	if !watched || own {
		return
	}
	if line := summarize(node.label, ev); line != "" {
		w.mu.Lock()
		if len(w.pending) < updatesBound {
			w.pending = append(w.pending, line)
		} else {
			w.dropped++
		}
		w.mu.Unlock()
	}
	// A change to who a held node's relations are is a change to what is
	// watched.
	if reshapes(ev) {
		w.refresh(ctx)
	}
}

// drain hands over the waiting summaries and forgets them.
func (w *watcher) drain() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	pending, dropped := w.pending, w.dropped
	w.pending, w.dropped = nil, 0
	w.mu.Unlock()
	if len(pending) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("skift: changes to the work this session holds, since the last tool call:\n")
	for _, line := range pending {
		b.WriteString("- " + line + "\n")
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "- and %d more not shown\n", dropped)
	}
	b.WriteString("show_node has the detail.")
	return b.String()
}

// reshapes reports whether an event changes a node's parent or its
// blockers.
func reshapes(ev *skiftv1.Event) bool {
	switch ev.GetOp() {
	case "add_edge", "remove_edge":
		return true
	case "update_node":
		return field(ev.GetBefore().AsMap(), "ParentID") != field(ev.GetAfter().AsMap(), "ParentID")
	}
	return false
}

// summarize is one line saying what happened to a node, or empty for an
// event not worth a line.
func summarize(label string, ev *skiftv1.Event) string {
	who := actor(ev.GetPrincipalKind())
	before, after := ev.GetBefore().AsMap(), ev.GetAfter().AsMap()
	reason := ""
	if r := ev.GetReason(); r != "" {
		reason = " (" + r + ")"
	}
	switch ev.GetOp() {
	case "add_comment":
		return fmt.Sprintf("%s: comment from %s: %q", label, who, excerpt(field(after, "Body")))
	case "edit_comment":
		return fmt.Sprintf("%s: a comment was edited by %s", label, who)
	case "update_node":
		changed := changedFields(before, after)
		if len(changed) == 0 {
			return ""
		}
		return fmt.Sprintf("%s: %s changed by %s", label, strings.Join(changed, ", "), who)
	case "drop_node":
		return fmt.Sprintf("%s: dropped by %s%s", label, who, reason)
	case "complete_node":
		return fmt.Sprintf("%s: completed by %s", label, who)
	case "reopen_node":
		return fmt.Sprintf("%s: reopened by %s%s", label, who, reason)
	case "add_edge":
		return fmt.Sprintf("%s: a blocker was added by %s", label, who)
	case "remove_edge":
		return fmt.Sprintf("%s: a blocker was removed by %s", label, who)
	case "hold_node":
		return fmt.Sprintf("%s: held by %s%s", label, who, reason)
	case "unhold_node":
		return fmt.Sprintf("%s: released from its hold by %s", label, who)
	case "release_lease":
		return fmt.Sprintf("%s: its lease was released by %s%s", label, who, reason)
	case "expire_lease":
		return fmt.Sprintf("%s: its lease expired", label)
	}
	return ""
}

// nodeFields are the fields of a node an agent working it cares about, in
// the order a summary names them, keyed as an event records them.
var nodeFields = []struct{ key, name string }{
	{"Title", "title"}, {"Body", "body"}, {"ParentID", "parent"}, {"Priority", "priority"},
	{"Kind", "kind"}, {"Labels", "labels"}, {"AssigneeKind", "assignee kind"}, {"Assignee", "assignee"},
}

func changedFields(before, after map[string]any) []string {
	var out []string
	for _, f := range nodeFields {
		if !jsonEqual(before[f.key], after[f.key]) {
			out = append(out, f.name)
		}
	}
	return out
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func field(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// excerpt is the start of a comment: its first line, cut short.
func excerpt(body string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	if r := []rune(line); len(r) > commentExcerpt {
		return string(r[:commentExcerpt]) + "…"
	}
	return line
}

func actor(kind skiftv1.PrincipalKind) string {
	switch kind {
	case skiftv1.PrincipalKind_PRINCIPAL_KIND_USER:
		return "a person"
	case skiftv1.PrincipalKind_PRINCIPAL_KIND_AGENT:
		return "an agent"
	case skiftv1.PrincipalKind_PRINCIPAL_KIND_SERVICE:
		return "a service"
	}
	return "someone"
}

// updatesTool hands the agent what changed under its work.
func (s *mcpServer) updatesTool() *mcpTool {
	return &mcpTool{
		name:        "updates",
		description: `Changes to the nodes this session holds, their parents and blockers, since the last call.`,
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"hook_event": map[string]any{"type": "string", "description": "Set by a hook: wrap the text as that event's additionalContext."},
			},
			"additionalProperties": false,
		},
		invoke: func(_ context.Context, raw json.RawMessage) mcptools.Result {
			var args struct {
				HookEvent string `json:"hook_event"`
			}
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &args); err != nil {
					return mcptools.Result{IsError: true, Content: textContent("updates: " + err.Error())}
				}
			}
			text := s.watch.drain()
			if text == "" || args.HookEvent == "" {
				return mcptools.Result{Content: textContent(text)}
			}
			wrapped, err := json.Marshal(map[string]any{
				"hookSpecificOutput": map[string]string{"hookEventName": args.HookEvent, "additionalContext": text},
			})
			if err != nil {
				return mcptools.Result{IsError: true, Content: textContent("updates: " + err.Error())}
			}
			return mcptools.Result{Content: textContent(string(wrapped))}
		},
	}
}

// ownGraph and ownWork record the request id of every write the tools
// send, so the watcher can tell the events this process caused.
type ownGraph struct {
	skiftv1connect.GraphServiceClient
	w *watcher
}

func (g ownGraph) ApplyPatch(ctx context.Context, req *skiftv1.ApplyPatchRequest) (*skiftv1.ApplyPatchResponse, error) {
	g.w.ownRequest(req.GetRequestId())
	return g.GraphServiceClient.ApplyPatch(ctx, req)
}

type ownWork struct {
	skiftv1connect.WorkServiceClient
	w *watcher
}

func (o ownWork) Release(ctx context.Context, req *skiftv1.ReleaseRequest) (*skiftv1.ReleaseResponse, error) {
	o.w.ownRequest(req.GetRequestId())
	return o.WorkServiceClient.Release(ctx, req)
}
