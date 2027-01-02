package cli_test

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"
	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/server"
)

// The CLI specs run the commands against an in-memory stand-in for the
// service, mounted on the real transport: the same server package `skift
// serve` uses, on a unix socket in a scratch directory. The stub keeps
// just enough state to answer the way the handlers do, and records every
// request so a spec can check what a command sent.

// expiredLease is the lease id the stub treats as no longer live.
const expiredLease = "01JEXPIRED00000000000000000"

type stub struct {
	skiftv1connect.UnimplementedEventServiceHandler

	mu       sync.Mutex
	nodes    []*skiftv1.Node
	projects map[string]*skiftv1.Project
	// projectOrder is the slugs in creation order, so ListProjects can
	// answer most recently active first as the handler does.
	projectOrder []string
	// leases are every lease handed out, by id. A lease expires the way
	// the server's do: a claim past its expiry returns the node to the
	// ready set.
	leases map[string]*stubLease
	// requests are every request message received, in order.
	requests []any
	// readyGate, when set, is closed by a spec to make work appear for a
	// waiting ClaimNext.
	readyGate chan struct{}
	// refsOnly makes ApplyPatch answer in the refs view, as the service
	// does when a request asks for no more, instead of echoing the node.
	refsOnly bool
	// reasons, when set, is what Explain answers with instead of the one
	// blocked reason it derives, so a spec can see every kind rendered.
	reasons []*skiftv1.Reason
	// edges are every edge a patch added, which GetNode reports for the
	// nodes at either end.
	edges []*skiftv1.Edge
	// unauthenticated makes ListProjects refuse the caller, as the service
	// does one it has mapped to no principal.
	unauthenticated bool
	// feed, when set, is what WatchEvents streams, until the caller goes
	// away, instead of its two canned events.
	feed chan *skiftv1.WatchEventsResponse
	// streams counts the WatchEvents streams open on feed.
	streams atomic.Int32
	// breakStream ends the open feed stream with an error, as a service
	// restarting does.
	breakStream chan struct{}
	// cursorsExpired makes WatchEvents refuse any cursor, as the service
	// refuses one older than its replay window.
	cursorsExpired atomic.Bool
	// entries are every entry a patch set, in the order set.
	entries []*skiftv1.Entry
}

// byRef finds a node by its reference, bare or qualified. Callers hold
// s.mu.
func (s *stub) byRef(ref string) *skiftv1.Node {
	for _, n := range s.nodes {
		if n.GetReference() == ref || strings.HasSuffix(n.GetReference(), ref) {
			return n
		}
	}
	return nil
}

// stubLease is a lease the stub handed out and its state.
type stubLease struct {
	node      *skiftv1.Node
	expiresAt time.Time
	reason    skiftv1.ReleaseReason
}

func newStub() *stub {
	return &stub{projects: map[string]*skiftv1.Project{}, leases: map[string]*stubLease{}}
}

func (s *stub) record(req any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
}

// last returns the most recent request of type T.
func last[T any](s *stub) T {
	GinkgoHelper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.requests) - 1; i >= 0; i-- {
		if req, ok := s.requests[i].(T); ok {
			return req
		}
	}
	var zero T
	Fail(fmt.Sprintf("no %T was received", zero))
	return zero
}

// count returns how many requests of type T were received.
func count[T any](s *stub) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, req := range s.requests {
		if _, ok := req.(T); ok {
			n++
		}
	}
	return n
}

func (s *stub) newNode(title string) *skiftv1.Node {
	n := &skiftv1.Node{
		Id:        fmt.Sprintf("01J%023d", len(s.nodes)+1),
		Number:    int64(len(s.nodes) + 1),
		Reference: fmt.Sprintf("platform#%d", len(s.nodes)+1),
		Kind:      "task",
		Title:     title,
		Status:    skiftv1.Status_STATUS_OPEN,
		Priority:  skiftv1.Priority_PRIORITY_P2,
		CreatedAt: timestamppb.Now(),
		Ready:     true,
	}
	s.nodes = append(s.nodes, n)
	return n
}

// newProject records a project the way CreateProject does, so a spec can
// give the stub a backlog of projects to list. The most recently created
// is the most recently active.
func (s *stub) newProject(slug, title string) *skiftv1.Project {
	p := &skiftv1.Project{
		Id:          fmt.Sprintf("01JPROJECT%016d", len(s.projects)+1),
		Slug:        slug,
		Title:       title,
		Priority:    skiftv1.Priority_PRIORITY_P2,
		NodeCounter: int64(len(s.nodes) + 1),
		CreatedAt:   timestamppb.Now(),
	}
	if _, ok := s.projects[slug]; !ok {
		s.projectOrder = append(s.projectOrder, slug)
	}
	s.projects[slug] = p
	return p
}

// lease renders a lease. An id the stub never handed out is rendered live,
// so specs can name leases without claiming first.
func (s *stub) lease(id string) *skiftv1.Lease {
	l := &skiftv1.Lease{Id: id, Holder: "01JAGENT000000000000000000", Harness: "skift", ExpiresAt: timestamppb.New(time.Now().Add(15 * time.Minute))}
	if held, ok := s.leases[id]; ok {
		l.NodeId = held.node.GetId()
		l.ExpiresAt = timestamppb.New(held.expiresAt)
		l.ReleaseReason = held.reason
	}
	return l
}

// expire releases every lease past its expiry, returning its node to the
// ready set, as the server's reaper does. Callers hold s.mu.
func (s *stub) expire() {
	for _, l := range s.leases {
		if l.reason == skiftv1.ReleaseReason_RELEASE_REASON_UNSPECIFIED && time.Now().After(l.expiresAt) {
			l.reason = skiftv1.ReleaseReason_RELEASE_REASON_EXPIRED
			l.node.Claimed, l.node.Ready = false, true
		}
	}
}

// ttlOr is the requested TTL, or the default.
func ttlOr(d *durationpb.Duration) time.Duration {
	if d == nil || d.AsDuration() <= 0 {
		return 15 * time.Minute
	}
	return d.AsDuration()
}

// GraphService.

func (s *stub) ApplyPatch(_ context.Context, req *skiftv1.ApplyPatchRequest) (*skiftv1.ApplyPatchResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.GetRequestId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, domain.ErrNoRequestID.Error()).WithCause(domain.ErrNoRequestID)
	}
	if req.GetProject() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, domain.ErrProjectRequired.Error()).WithCause(domain.ErrProjectRequired)
	}
	res := &skiftv1.ApplyPatchResponse{Aliases: map[string]string{}, RequestId: req.GetRequestId()}
	for _, op := range req.GetOps() {
		switch o := op.GetOp().(type) {
		case *skiftv1.PatchOp_CreateNode:
			n := s.newNode(o.CreateNode.GetTitle())
			n.Body = o.CreateNode.GetBody()
			n.Labels = o.CreateNode.GetLabels()
			if k := o.CreateNode.GetKind(); k != "" {
				n.Kind = k
			}
			if p := o.CreateNode.GetPriority(); p != skiftv1.Priority_PRIORITY_UNSPECIFIED {
				n.Priority = p
			}
			n.Blocked = len(o.CreateNode.GetBlockedBy()) > 0
			n.Ready = !n.Blocked
			res.EventCount++
			if s.refsOnly {
				res.Nodes = append(res.Nodes, &skiftv1.Node{Number: n.GetNumber(), Reference: n.GetReference(), Status: n.GetStatus(), Ready: n.GetReady(), Blocked: n.GetBlocked()})
			} else {
				res.Nodes = append(res.Nodes, n)
			}
			if alias := o.CreateNode.GetAlias(); alias != "" {
				res.Aliases[alias] = n.GetReference()
			}
		case *skiftv1.PatchOp_CompleteNode:
			if req.GetLeaseId() == expiredLease {
				return nil, connect.NewError(connect.CodeFailedPrecondition, domain.ErrLeaseNotLive.Error()).WithCause(domain.ErrLeaseNotLive)
			}
			if len(s.nodes) > 0 {
				n := s.nodes[0]
				n.Status = skiftv1.Status_STATUS_DONE
				n.Ready = false
				res.EventCount++
				if s.refsOnly {
					res.Nodes = append(res.Nodes, &skiftv1.Node{Number: n.GetNumber(), Reference: n.GetReference(), Status: n.GetStatus()})
				} else {
					res.Nodes = append(res.Nodes, n)
				}
			}
		case *skiftv1.PatchOp_UpdateNode:
			if len(s.nodes) > 0 {
				n := s.nodes[0]
				if o.UpdateNode.Title != nil {
					n.Title = o.UpdateNode.GetTitle()
				}
				if o.UpdateNode.Body != nil {
					n.Body = o.UpdateNode.GetBody()
				}
				if o.UpdateNode.Kind != nil {
					n.Kind = o.UpdateNode.GetKind()
				}
				if o.UpdateNode.Priority != nil {
					n.Priority = o.UpdateNode.GetPriority()
				}
				if o.UpdateNode.Labels != nil {
					n.Labels = o.UpdateNode.GetLabels().GetValues()
				}
				res.EventCount++
				if s.refsOnly {
					res.Nodes = append(res.Nodes, &skiftv1.Node{Number: n.GetNumber(), Reference: n.GetReference(), Status: n.GetStatus(), Ready: n.GetReady(), Blocked: n.GetBlocked()})
				} else {
					res.Nodes = append(res.Nodes, n)
				}
			}
		case *skiftv1.PatchOp_DropNode:
			if len(s.nodes) > 0 {
				n := s.nodes[0]
				n.Status = skiftv1.Status_STATUS_DROPPED
				n.Ready = false
				res.EventCount++
				res.Dropped = append(res.Dropped, n.GetReference())
				res.Nodes = append(res.Nodes, &skiftv1.Node{Number: n.GetNumber(), Reference: n.GetReference(), Status: n.GetStatus()})
			}
		case *skiftv1.PatchOp_AddEdge:
			s.edges = append(s.edges, &skiftv1.Edge{From: o.AddEdge.GetFrom(), To: o.AddEdge.GetTo(), Kind: skiftv1.EdgeKind_EDGE_KIND_BLOCKS})
			res.EventCount++
		case *skiftv1.PatchOp_HoldNode:
			if n := s.byRef(o.HoldNode.GetNode()); n != nil {
				n.Held, n.Ready = true, false
				res.EventCount++
			}
		case *skiftv1.PatchOp_UnholdNode:
			if n := s.byRef(o.UnholdNode.GetNode()); n != nil {
				n.Held, n.Ready = false, true
				res.EventCount++
			}
		case *skiftv1.PatchOp_AddComment, *skiftv1.PatchOp_EstimateNode, *skiftv1.PatchOp_RemoveEntry:
			// Recorded; nothing to return.
		case *skiftv1.PatchOp_SetEntry:
			e := o.SetEntry
			s.entries = append(s.entries, &skiftv1.Entry{Namespace: e.GetNamespace(), Key: e.GetKey(), Value: e.GetValue()})
			res.EventCount++
		default:
			return nil, connect.Errorf(connect.CodeUnimplemented, "stub: %T", o)
		}
	}
	return res, nil
}

// ListEntries answers with the entries patches set, of one namespace
// when the request names it, as the handler filters them.
func (s *stub) ListEntries(_ context.Context, req *skiftv1.ListEntriesRequest) (*skiftv1.ListEntriesResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &skiftv1.ListEntriesResponse{}
	for _, e := range s.entries {
		if req.GetNamespace() == "" || e.GetNamespace() == req.GetNamespace() {
			res.Entries = append(res.Entries, e)
		}
	}
	return res, nil
}

func (s *stub) GetNode(_ context.Context, req *skiftv1.GetNodeRequest) (*skiftv1.GetNodeResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.nodes) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrNodeNotFound.Error()).WithCause(domain.ErrNodeNotFound)
	}
	n := s.nodes[0]
	if found := s.byRef(req.GetNode()); found != nil {
		n = found
	}
	res := &skiftv1.GetNodeResponse{
		Node:         project(n, req.GetView(), skiftv1.View_VIEW_FULL),
		Inputs:       &skiftv1.InputsHint{Count: int32(len(s.nodes) - 1), Bytes: 42}, //nolint:gosec // a spec's node count
		CommentsHint: stubCommentsHint(),
	}
	ref, id := n.GetReference(), n.GetId()
	for _, e := range s.edges {
		if strings.HasSuffix(ref, e.GetFrom()) || strings.HasSuffix(ref, e.GetTo()) || e.GetFrom() == id || e.GetTo() == id {
			res.Edges = append(res.Edges, e)
		}
	}
	for id, held := range s.leases {
		if held.node == n && held.reason == skiftv1.ReleaseReason_RELEASE_REASON_UNSPECIFIED {
			res.Lease = s.lease(id)
		}
	}
	// The full view is the one that carries content, and cost is content:
	// the node's current estimate and the rollup over its subtree.
	if req.GetView() == skiftv1.View_VIEW_FULL || req.GetView() == skiftv1.View_VIEW_UNSPECIFIED {
		res.Estimate = &skiftv1.Usage{
			Kind: skiftv1.UsageKind_USAGE_KIND_ESTIMATE, Model: "claude-opus-5",
			InputTokens: 120000, OutputTokens: 8000, Basis: "two nodes of the same shape",
		}
		res.Usage = &skiftv1.Rollup{
			Actual:   []*skiftv1.ModelTotals{{Model: "claude-opus-5", Records: 2, InputTokens: 2000, OutputTokens: 400}},
			Estimate: []*skiftv1.ModelTotals{{Model: "claude-opus-5", Records: 1, InputTokens: 120000, OutputTokens: 8000}},
		}
	}
	return res, nil
}

// GetInputs answers with every node but the last as an input of the last,
// each carrying a result, which is enough for a spec to check what a
// command sent and printed.
func (s *stub) GetInputs(_ context.Context, req *skiftv1.GetInputsRequest) (*skiftv1.GetInputsResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.nodes) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrNodeNotFound.Error()).WithCause(domain.ErrNodeNotFound)
	}
	res := &skiftv1.GetInputsResponse{}
	for _, n := range s.nodes[:len(s.nodes)-1] {
		body := "result of " + n.GetTitle()
		in := &skiftv1.Input{Node: n, Bytes: int64(len(body))}
		if req.GetView() != skiftv1.View_VIEW_SUMMARY && req.GetView() != skiftv1.View_VIEW_REFS {
			in.Result = &skiftv1.Result{Body: body}
		}
		res.Inputs = append(res.Inputs, in)
	}
	return res, nil
}

// ListNodes filters the stub's nodes the way the handler does — status,
// kind, labels and assignee kind narrow the page, never widen it — and
// projects each through the requested view, which defaults to a summary.
func (s *stub) ListNodes(_ context.Context, req *skiftv1.ListNodesRequest) (*skiftv1.ListNodesResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &skiftv1.ListNodesResponse{}
	for _, n := range s.nodes {
		if !matches(n, req) {
			continue
		}
		res.Nodes = append(res.Nodes, project(n, req.GetView(), skiftv1.View_VIEW_SUMMARY))
	}
	return res, nil
}

// matches reports whether a node passes every filter the request sets.
func matches(n *skiftv1.Node, req *skiftv1.ListNodesRequest) bool {
	f := req.GetFilter()
	if st := f.GetStatus(); st != skiftv1.Status_STATUS_UNSPECIFIED && n.GetStatus() != st {
		return false
	}
	if kinds := f.GetKinds(); len(kinds) > 0 && !slices.Contains(kinds, n.GetKind()) {
		return false
	}
	if ak := f.GetAssigneeKind(); ak != skiftv1.AssigneeKind_ASSIGNEE_KIND_UNSPECIFIED && n.GetAssigneeKind() != ak {
		return false
	}
	for _, want := range f.GetLabels() {
		if !slices.Contains(n.GetLabels(), want) {
			return false
		}
	}
	return true
}

// project is a stored node as a response carries it: a copy, because the
// stub goes on changing the nodes it keeps after the response is built,
// projected through the server's own view for the RPC's default when the
// request names none.
func project(n *skiftv1.Node, view, def skiftv1.View) *skiftv1.Node {
	return server.ProjectNode(proto.Clone(n).(*skiftv1.Node), server.ViewOr(view, def)) //nolint:forcetypeassert // Clone returns the same type
}

func (s *stub) Explain(_ context.Context, req *skiftv1.ExplainRequest) (*skiftv1.ExplainResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.nodes) < 2 {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrNodeNotFound.Error()).WithCause(domain.ErrNodeNotFound)
	}
	reasons := s.reasons
	if reasons == nil {
		reasons = []*skiftv1.Reason{{Reason: &skiftv1.Reason_Blocked{Blocked: &skiftv1.BlockedReason{Blocker: s.nodes[0]}}}}
	}
	return &skiftv1.ExplainResponse{Node: s.nodes[1], Reasons: reasons}, nil
}

func (s *stub) Search(_ context.Context, req *skiftv1.SearchRequest) (*skiftv1.SearchResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &skiftv1.SearchResponse{}
	for _, n := range s.nodes {
		res.Hits = append(res.Hits, &skiftv1.SearchHit{Node: n, Snippet: "<b>" + req.GetQuery() + "</b>"})
	}
	return res, nil
}

func (s *stub) CreateProject(_ context.Context, req *skiftv1.CreateProjectRequest) (*skiftv1.CreateProjectResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	// A title of Forbidden is refused the way policy refuses, with a
	// detail attached, so a spec can see how a denial is rendered.
	if req.GetTitle() == "Forbidden" {
		denied := connect.Errorf(connect.CodePermissionDenied, "no rule permits agent create_project")
		if detail, err := connectproto.NewErrorDetail(&skiftv1.Project{Slug: "policy", Title: "default bundle"}); err == nil {
			denied = denied.WithDetail(detail)
		}
		return nil, denied
	}
	slug := req.GetSlug()
	if slug == "" {
		slug = "derived"
	}
	p := s.newProject(slug, req.GetTitle())
	p.Priority = req.GetPriority()
	p.VcsUrl = req.GetVcsUrl()
	return &skiftv1.CreateProjectResponse{Project: p}, nil
}

func (s *stub) UpdateProject(_ context.Context, req *skiftv1.UpdateProjectRequest) (*skiftv1.UpdateProjectResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[req.GetProject()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrProjectNotFound.Error()).WithCause(domain.ErrProjectNotFound)
	}
	if req.VcsUrl != nil {
		p.VcsUrl = req.GetVcsUrl()
	}
	if req.Traits != nil {
		p.Traits = req.GetTraits().GetTraits()
	}
	return &skiftv1.UpdateProjectResponse{Project: p}, nil
}

func (s *stub) GetProject(_ context.Context, req *skiftv1.GetProjectRequest) (*skiftv1.GetProjectResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[req.GetProject()]
	if !ok {
		missing := &domain.NotFoundError{Ref: domain.Ref{Project: req.GetProject()}, Missing: domain.MissingProject}
		return nil, connect.NewError(connect.CodeNotFound, missing.Error()).WithCause(missing)
	}
	return &skiftv1.GetProjectResponse{Project: p}, nil
}

func (s *stub) ListProjects(_ context.Context, req *skiftv1.ListProjectsRequest) (*skiftv1.ListProjectsResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unauthenticated {
		return nil, connect.NewError(connect.CodeUnauthenticated, "no principal for this caller")
	}
	res := &skiftv1.ListProjectsResponse{NextPageToken: "next"}
	for i := len(s.projectOrder) - 1; i >= 0; i-- {
		p := s.projects[s.projectOrder[i]]
		if p.GetArchivedAt() != nil && !req.GetIncludeArchived() {
			continue
		}
		res.Projects = append(res.Projects, p)
	}
	return res, nil
}

func (s *stub) ArchiveProject(_ context.Context, req *skiftv1.ArchiveProjectRequest) (*skiftv1.ArchiveProjectResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[req.GetProject()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrProjectNotFound.Error()).WithCause(domain.ErrProjectNotFound)
	}
	p.ArchivedAt = timestamppb.Now()
	return &skiftv1.ArchiveProjectResponse{Project: p}, nil
}

func (s *stub) HoldProject(_ context.Context, req *skiftv1.HoldProjectRequest) (*skiftv1.HoldProjectResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[req.GetProject()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrProjectNotFound.Error()).WithCause(domain.ErrProjectNotFound)
	}
	p.Hold = &skiftv1.Hold{At: timestamppb.Now(), By: "01HZZZZZZZZZZZZZZZZZZZZZZU", Reason: req.GetReason()}
	return &skiftv1.HoldProjectResponse{Project: p, HeldCount: int32(len(s.nodes))}, nil
}

func (s *stub) UnholdProject(_ context.Context, req *skiftv1.UnholdProjectRequest) (*skiftv1.UnholdProjectResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[req.GetProject()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, domain.ErrProjectNotFound.Error()).WithCause(domain.ErrProjectNotFound)
	}
	p.Hold = nil
	return &skiftv1.UnholdProjectResponse{Project: p}, nil
}

func (s *stub) Focus(_ context.Context, req *skiftv1.FocusRequest) (*skiftv1.FocusResponse, error) {
	s.record(req)
	return &skiftv1.FocusResponse{
		Group: "01HZZZZZZZZZZZZZZZZZZZZZZF", HeldCount: int32(len(req.GetKeep())),
	}, nil
}

func (s *stub) ClearFocus(_ context.Context, req *skiftv1.ClearFocusRequest) (*skiftv1.ClearFocusResponse, error) {
	s.record(req)
	return &skiftv1.ClearFocusResponse{ReleasedCount: 1}, nil
}

// WorkService.

func (s *stub) ready() []*skiftv1.Node {
	s.expire()
	var out []*skiftv1.Node
	for _, n := range s.nodes {
		if n.GetReady() {
			out = append(out, n)
		}
	}
	return out
}

func (s *stub) Ready(_ context.Context, req *skiftv1.ReadyRequest) (*skiftv1.ReadyResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	res := &skiftv1.ReadyResponse{Nodes: s.ready()}
	if len(res.Nodes) == 0 {
		for _, n := range s.nodes {
			if n.GetHeld() {
				res.HeldCount++
			}
		}
	}
	return res, nil
}

// stubCommentsHint is the comments hint every node the stub hands out
// carries: one unresolved comment, so a spec can see the hint pass through.
func stubCommentsHint() *skiftv1.CommentsHint {
	return &skiftv1.CommentsHint{Unresolved: 1, LatestAt: timestamppb.Now()}
}

// ClaimNext hands out the first ready node, or waits for one up to the
// request's wait, bounded like the real handler.
func (s *stub) ClaimNext(ctx context.Context, req *skiftv1.ClaimNextRequest) (*skiftv1.ClaimNextResponse, error) {
	s.record(req)
	deadline := time.Now().Add(min(req.GetWait().AsDuration(), domain.MaxClaimWait))
	for {
		s.mu.Lock()
		ready := s.ready()
		gate := s.readyGate
		s.mu.Unlock()
		if len(ready) > 0 {
			n := ready[0]
			n.Ready, n.Claimed = false, true
			s.mu.Lock()
			id := fmt.Sprintf("01JLEASE%019d", len(s.leases)+1)
			s.leases[id] = &stubLease{node: n, expiresAt: time.Now().Add(ttlOr(req.GetTtl()))}
			l := s.lease(id)
			s.mu.Unlock()
			return &skiftv1.ClaimNextResponse{Node: n, Lease: l, Comments: stubCommentsHint()}, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return &skiftv1.ClaimNextResponse{}, nil
		}
		select {
		case <-ctx.Done():
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err().Error()).WithCause(ctx.Err())
		case <-gate:
		case <-time.After(min(remaining, 20*time.Millisecond)):
		}
	}
}

// Claim answers as a service too old for it does. No command sends it: the
// CLI and the MCP tools claim through ClaimNext alone.
func (s *stub) Claim(_ context.Context, req *skiftv1.ClaimRequest) (*skiftv1.ClaimResponse, error) {
	s.record(req)
	return nil, connect.NewError(connect.CodeUnimplemented, "Claim is not served here")
}

func (s *stub) Heartbeat(_ context.Context, req *skiftv1.HeartbeatRequest) (*skiftv1.HeartbeatResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if req.GetLeaseId() == expiredLease {
		return nil, connect.NewError(connect.CodeFailedPrecondition, domain.ErrLeaseNotLive.Error()).WithCause(domain.ErrLeaseNotLive)
	}
	if held, ok := s.leases[req.GetLeaseId()]; ok {
		if held.reason != skiftv1.ReleaseReason_RELEASE_REASON_UNSPECIFIED {
			return nil, connect.NewError(connect.CodeFailedPrecondition, domain.ErrLeaseNotLive.Error()).WithCause(domain.ErrLeaseNotLive)
		}
		held.expiresAt = time.Now().Add(ttlOr(req.GetTtl()))
	}
	return &skiftv1.HeartbeatResponse{Lease: s.lease(req.GetLeaseId())}, nil
}

func (s *stub) Release(_ context.Context, req *skiftv1.ReleaseRequest) (*skiftv1.ReleaseResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.leases[req.GetLeaseId()]; ok {
		held.reason = req.GetReason()
		held.node.Claimed, held.node.Ready = false, true
	}
	l := s.lease(req.GetLeaseId())
	l.ReleaseReason = req.GetReason()
	return &skiftv1.ReleaseResponse{Lease: l}, nil
}

// ReportUsage records the report and answers with the record the service
// would have stored, so a spec can check what the command sent.
func (s *stub) ReportUsage(_ context.Context, req *skiftv1.ReportUsageRequest) (*skiftv1.ReportUsageResponse, error) {
	s.record(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.GetLeaseId() == expiredLease {
		return nil, connect.NewError(connect.CodeFailedPrecondition, domain.ErrLeaseNotLive.Error()).WithCause(domain.ErrLeaseNotLive)
	}
	return &skiftv1.ReportUsageResponse{Usage: &skiftv1.Usage{
		LeaseId: req.GetLeaseId(), Model: req.GetModel(), Kind: skiftv1.UsageKind_USAGE_KIND_ACTUAL,
		InputTokens: req.GetInputTokens(), OutputTokens: req.GetOutputTokens(),
		CacheReadTokens: req.GetCacheReadTokens(), CacheWriteTokens: req.GetCacheWriteTokens(),
		CreatedAt: timestamppb.Now(),
	}}, nil
}

// EventService.

func (s *stub) WatchEvents(ctx context.Context, req *skiftv1.WatchEventsRequest, stream skiftv1connect.EventServiceWatchEventsServerStream) error {
	s.record(req)
	if s.feed != nil {
		if s.cursorsExpired.Load() && req.GetCursor() != "" {
			return connect.NewError(connect.CodeOutOfRange, domain.ErrCursorExpired.Error())
		}
		s.streams.Add(1)
		defer s.streams.Add(-1)
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-s.breakStream:
				return connect.NewError(connect.CodeUnavailable, "the service is restarting")
			case res := <-s.feed:
				if err := stream.Send(res); err != nil {
					return err
				}
			}
		}
	}
	for i := 1; i <= 2; i++ {
		if err := stream.Send(&skiftv1.WatchEventsResponse{
			Event:  &skiftv1.Event{Id: fmt.Sprintf("01JEVENT%018d", i), Op: "create_node", OccurredAt: timestamppb.Now()},
			Cursor: fmt.Sprintf("c%d", i),
		}); err != nil {
			return err
		}
	}
	return nil
}

// serve mounts the stub on a socket in a scratch directory for the length
// of the spec and returns the socket path.
func serve(s *stub) string {
	GinkgoHelper()
	socket := filepath.Join(GinkgoT().TempDir(), "skift.sock")
	srv := server.New(server.Config{SocketPath: socket, ShutdownTimeout: 2 * time.Second, Logger: slog.New(slog.NewTextHandler(GinkgoWriter, nil))},
		server.Services{Graph: s, Work: s, Events: s}, nil)
	Expect(srv.Listen()).To(Succeed())
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(stopped)
		Expect(srv.Serve(ctx)).To(Succeed())
	}()
	DeferCleanup(func() {
		cancel()
		Eventually(stopped, 5*time.Second).Should(BeClosed())
	})
	return socket
}
