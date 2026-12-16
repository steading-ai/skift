package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"
	"github.com/steading-ai/skift/internal/domain"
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
	// refreshTimeout bounds one recompute of the watched set.
	refreshTimeout = 10 * time.Second
	// commentExcerpt is how much of a comment a summary quotes.
	commentExcerpt = 120
	// maxAncestors bounds the parent chain read above a held node.
	maxAncestors = 16
)

// news is how each watched operation reads in a summary, after the node
// and before who did it, and whether the event's reason follows.
var news = map[string]struct {
	phrase string
	reason bool
}{
	domain.OpEditComment:  {"a comment was edited", false},
	domain.OpDropNode:     {"dropped", true},
	domain.OpCompleteNode: {"completed", false},
	domain.OpReopenNode:   {"reopened", true},
	domain.OpAddEdge:      {"a blocker was added", false},
	domain.OpRemoveEdge:   {"a blocker was removed", false},
	domain.OpHoldNode:     {"held", true},
	domain.OpUnholdNode:   {"released from its hold", false},
	domain.OpReleaseLease: {"its lease was released", true},
}

// watchedOps are the operations worth telling an agent about: those news
// phrases, and the three summarize words itself. Claims, heartbeats,
// artifacts and node creation are left out: they are the ordinary traffic
// of work, not news about it.
var watchedOps = append(slices.Sorted(maps.Keys(news)), domain.OpAddComment, domain.OpUpdateNode, domain.OpExpireLease)

// watcher follows the change stream for the nodes this process holds.
type watcher struct {
	events skiftv1connect.EventServiceClient
	graph  skiftv1connect.GraphServiceClient
	log    *slog.Logger
	// held lists the leases this process holds.
	held func() []*leaseHold

	mu sync.Mutex
	// related labels the nodes watched for their relation to a held one,
	// by id: its ancestors and its blockers.
	related map[string]string
	pending []string
	dropped int
	// own is a ring of the request ids this process sent.
	own     [ownRequestsBound]string
	ownNext int
	// cur is the stream open while a lease is held; nil while none is.
	cur *stream
	// closed is set once the process shuts down, after which no stream
	// opens.
	closed bool

	// loops counts the running stream and refresh loops, for shutdown to
	// wait on.
	loops sync.WaitGroup
}

// stream is one opening of the change stream, from the first lease held
// to the last released. Each has its own position and its own refresh
// requests, so one that is ending never acts on the next.
type stream struct {
	ctx    context.Context
	cancel context.CancelFunc
	// cursor is the stream's position, guarded by the watcher's mu.
	cursor string
	// stale asks for the related nodes to be recomputed; a request made
	// while one is waiting is the same request.
	stale chan struct{}
}

func newWatcher(events skiftv1connect.EventServiceClient, graph skiftv1connect.GraphServiceClient, held func() []*leaseHold, log *slog.Logger) *watcher {
	return &watcher{events: events, graph: graph, held: held, log: log, related: map[string]string{}}
}

func newStream() *stream {
	ctx, cancel := context.WithCancel(context.Background())
	return &stream{ctx: ctx, cancel: cancel, stale: make(chan struct{}, 1)}
}

func (st *stream) requestRefresh() {
	select {
	case st.stale <- struct{}{}:
	default:
	}
}

// ownRequest records a request id this process sent, so the events it
// caused are not reported back to the agent that caused them.
func (w *watcher) ownRequest(id string) {
	if w == nil || id == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.own[w.ownNext] = id
	w.ownNext = (w.ownNext + 1) % ownRequestsBound
}

// changed is told the held leases changed. The first opens the stream and
// the last closes it; any other has the related nodes recomputed.
// Summaries already waiting stay for the next updates call.
//
// The stream opens from the moment it is opened, a moment after the
// claim: a change made between the two is not reported.
func (w *watcher) changed() {
	if w == nil {
		return
	}
	w.mu.Lock()
	held := len(w.held())
	var start, stop *stream
	switch {
	case held == 0 && w.cur != nil:
		stop, w.cur = w.cur, nil
		w.related = map[string]string{}
	case held > 0 && w.cur == nil && !w.closed:
		w.cur = newStream()
		start = w.cur
		w.loops.Add(2)
	}
	if w.cur != nil {
		w.cur.requestRefresh()
	}
	w.mu.Unlock()
	if stop != nil {
		stop.cancel()
	}
	if start != nil {
		go func() {
			defer w.loops.Done()
			w.follow(start)
		}()
		go func() {
			defer w.loops.Done()
			w.refresher(start)
		}()
	}
}

// close stops any stream from opening, for a process shutting down.
func (w *watcher) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
}

// wait blocks until every loop has ended.
func (w *watcher) wait() {
	if w != nil {
		w.loops.Wait()
	}
}

// refresher recomputes the related nodes whenever they are stale, until
// the stream ends. A recompute that fails keeps what was watched before
// and is tried again.
func (w *watcher) refresher(st *stream) {
	var retry <-chan time.Time
	backoff := time.Second
	for {
		select {
		case <-st.ctx.Done():
			return
		case <-st.stale:
		case <-retry:
		}
		ctx, cancel := context.WithTimeout(st.ctx, refreshTimeout)
		related, err := w.relatedNodes(ctx)
		cancel()
		w.mu.Lock()
		if w.cur == st {
			if err != nil {
				for id, label := range w.related {
					if _, ok := related[id]; !ok {
						related[id] = label
					}
				}
			}
			w.related = related
		}
		w.mu.Unlock()
		retry = nil
		if err != nil && st.ctx.Err() == nil {
			w.log.Warn("could not read what the held nodes relate to; trying again", "error", err, "retry_in", backoff)
			retry = time.After(backoff)
			backoff = min(backoff*2, watchRetryMax)
		} else {
			backoff = time.Second
		}
	}
}

// relatedNodes is every held node's ancestors and blockers, each labelled
// by how it relates to the held node.
func (w *watcher) relatedNodes(ctx context.Context) (map[string]string, error) {
	related := map[string]string{}
	refs := map[string]map[string]string{} // by project id
	var errs []error
	for _, h := range w.held() {
		errs = append(errs, w.relate(ctx, h, refs, related))
	}
	return related, errors.Join(errs...)
}

// relate adds to related the nodes that block h's node and its ancestors
// by parent. refs caches each project's references, listed at most once.
func (w *watcher) relate(ctx context.Context, h *leaseHold, refs map[string]map[string]string, related map[string]string) error {
	// Only the full view carries a node's parent.
	res, err := w.graph.GetNode(ctx, &skiftv1.GetNodeRequest{Node: h.ref, View: skiftv1.View_VIEW_FULL})
	if err != nil {
		return fmt.Errorf("read %s: %w", h.ref, err)
	}
	var blockers []string
	for _, e := range res.GetEdges() {
		if e.GetTo() == h.nodeID && e.GetKind() == skiftv1.EdgeKind_EDGE_KIND_BLOCKS {
			blockers = append(blockers, e.GetFrom())
		}
	}
	parent := res.GetNode().GetParentId()
	if len(blockers) == 0 && parent == "" {
		return nil
	}
	// Edges and parents name nodes by id, and a request names a node only
	// by reference, so the project's listing is what turns one into the
	// other.
	project, ok := refs[h.projectID]
	if !ok {
		project, err = w.references(ctx, h.projectID)
		if err != nil {
			return fmt.Errorf("list the project of %s: %w", h.ref, err)
		}
		refs[h.projectID] = project
	}
	for _, id := range blockers {
		if _, seen := related[id]; !seen {
			related[id] = relatedLabel(project[id], "blocker", h.ref)
		}
	}
	relation := "parent"
	for depth := 0; parent != "" && depth < maxAncestors; depth++ {
		if _, seen := related[parent]; seen {
			return nil
		}
		ref := project[parent]
		related[parent] = relatedLabel(ref, relation, h.ref)
		relation = "ancestor"
		if ref == "" {
			return nil
		}
		up, err := w.graph.GetNode(ctx, &skiftv1.GetNodeRequest{Node: ref, View: skiftv1.View_VIEW_FULL})
		if err != nil {
			return fmt.Errorf("read %s, above %s: %w", ref, h.ref, err)
		}
		parent = up.GetNode().GetParentId()
	}
	return nil
}

// references maps the id of every node in a project to its reference.
func (w *watcher) references(ctx context.Context, projectID string) (map[string]string, error) {
	out := map[string]string{}
	err := eachPage(0, func(token string) (string, error) {
		res, err := w.graph.ListNodes(ctx, &skiftv1.ListNodesRequest{
			Filter: &skiftv1.NodeFilter{Projects: []string{projectID}}, View: skiftv1.View_VIEW_SUMMARY,
			PageSize: domain.MaxPageSize, PageToken: token,
		})
		for _, n := range res.GetNodes() {
			out[n.GetId()] = n.GetReference()
		}
		return res.GetNextPageToken(), err
	})
	return out, err
}

// relatedLabel names a node by how it relates to a held one.
func relatedLabel(ref, relation, heldRef string) string {
	if ref != "" {
		return fmt.Sprintf("%s (%s of %s)", ref, relation, heldRef)
	}
	return fmt.Sprintf("a %s of %s", relation, heldRef)
}

// follow reads the change stream until it ends, reopening it from its
// cursor when it breaks, and from now when the cursor has fallen out of
// the service's replay window.
func (w *watcher) follow(st *stream) {
	backoff := time.Second
	for st.ctx.Err() == nil {
		w.mu.Lock()
		cursor := st.cursor
		w.mu.Unlock()
		received, err := w.read(st, cursor)
		if st.ctx.Err() != nil {
			return
		}
		if connect.CodeOf(err) == connect.CodeOutOfRange {
			w.resync(st)
		} else if err != nil {
			w.log.Warn("change stream broke; reopening it", "error", err, "retry_in", backoff)
		}
		if received {
			backoff = time.Second
		}
		select {
		case <-st.ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, watchRetryMax)
	}
}

// resync starts the stream again from now, after the changes since its
// cursor are no longer kept, and says so to the agent: what happened in
// between is unknown.
func (w *watcher) resync(st *stream) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cur != st {
		return
	}
	st.cursor = ""
	w.add("the change stream fell behind, so changes may be missing from this list")
	st.requestRefresh()
}

// read consumes one stream until it ends, and reports whether it
// delivered anything.
func (w *watcher) read(st *stream, cursor string) (bool, error) {
	events, err := w.events.WatchEvents(st.ctx, &skiftv1.WatchEventsRequest{Cursor: cursor, Ops: watchedOps})
	if err != nil {
		return false, err
	}
	defer events.Close() //nolint:errcheck // the stream ends with the read
	received := false
	for {
		res, err := events.Receive()
		if errors.Is(err, io.EOF) {
			return received, nil
		}
		if err != nil {
			return received, err
		}
		received = true
		w.mu.Lock()
		if w.cur == st && res.GetCursor() != "" {
			st.cursor = res.GetCursor()
		}
		w.mu.Unlock()
		if ev := res.GetEvent(); ev != nil {
			w.observe(st, ev)
		}
	}
}

// observe summarises one event when it is news about a watched node from
// someone else.
func (w *watcher) observe(st *stream, ev *skiftv1.Event) {
	label, watched := w.label(ev.GetNodeId())
	w.mu.Lock()
	defer w.mu.Unlock()
	if !watched || w.cur != st {
		return
	}
	// A change to who a held node's relations are is a change to what is
	// watched, whoever made it.
	if reshapes(ev) {
		st.requestRefresh()
	}
	if id := ev.GetRequestId(); id != "" && slices.Contains(w.own[:], id) {
		return
	}
	if line := summarize(label, ev); line != "" {
		w.add(line)
	}
}

// add keeps a summary for the next updates call. Callers hold mu.
func (w *watcher) add(line string) {
	if len(w.pending) < updatesBound {
		w.pending = append(w.pending, line)
	} else {
		w.dropped++
	}
}

// label is how a summary names a watched node: a held node by its
// reference, any other by how it relates to one.
func (w *watcher) label(nodeID string) (string, bool) {
	for _, h := range w.held() {
		if h.nodeID == nodeID {
			return h.ref, true
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	label, ok := w.related[nodeID]
	return label, ok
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
	case domain.OpAddEdge, domain.OpRemoveEdge:
		return true
	case domain.OpUpdateNode:
		return field(ev.GetBefore(), "ParentID") != field(ev.GetAfter(), "ParentID")
	}
	return false
}

// summarize is one line saying what happened to a node, or empty for an
// event not worth a line.
func summarize(label string, ev *skiftv1.Event) string {
	who := actor(ev.GetPrincipalKind())
	switch ev.GetOp() {
	case domain.OpAddComment:
		return fmt.Sprintf("%s: comment from %s: %q", label, who, excerpt(field(ev.GetAfter(), "Body")))
	case domain.OpUpdateNode:
		changed := changedFields(ev.GetBefore(), ev.GetAfter())
		if len(changed) == 0 {
			return ""
		}
		return fmt.Sprintf("%s: %s changed by %s", label, strings.Join(changed, ", "), who)
	case domain.OpExpireLease:
		return label + ": its lease expired"
	}
	n, ok := news[ev.GetOp()]
	if !ok {
		return ""
	}
	line := fmt.Sprintf("%s: %s by %s", label, n.phrase, who)
	if r := ev.GetReason(); n.reason && r != "" {
		line += " (" + r + ")"
	}
	return line
}

// nodeFields are the fields of a node an agent working it cares about, in
// the order a summary names them, keyed as an event records them.
var nodeFields = []struct{ key, name string }{
	{"Title", "title"}, {"Body", "body"}, {"ParentID", "parent"}, {"Priority", "priority"},
	{"Kind", "kind"}, {"Labels", "labels"}, {"AssigneeKind", "assignee kind"}, {"Assignee", "assignee"},
}

func changedFields(before, after *structpb.Struct) []string {
	var out []string
	for _, f := range nodeFields {
		if !proto.Equal(before.GetFields()[f.key], after.GetFields()[f.key]) {
			out = append(out, f.name)
		}
	}
	return out
}

func field(s *structpb.Struct, key string) string {
	return s.GetFields()[key].GetStringValue()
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
	case skiftv1.PrincipalKind_PRINCIPAL_KIND_ORCHESTRATOR:
		return "an orchestrator"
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
		schema:      hookEventSchema(),
		invoke: func(_ context.Context, raw json.RawMessage) mcptools.Result {
			return hookResult("updates", raw, s.watch.drain())
		},
	}
}
