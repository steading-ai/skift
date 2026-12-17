package mcptools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/codec"
)

// The tools skift mcp offers. Each is one CLI command with its flags as
// arguments. A description says what the tool does and the traps its name
// and schema cannot show, and a property says only what its name and type
// do not: every word is in each context window that loads skift.

// filterSchema is the filter arguments ready and claim share.
func filterSchema() map[string]any {
	return map[string]any{
		"projects":      stringsProp(""),
		"kind":          stringProp(""),
		"assignee_kind": enumProp("", enumChoices[skiftv1.AssigneeKind]()),
		"labels":        stringsProp("Nodes carrying all of them."),
		"min_priority":  enumProp("", enumChoices[skiftv1.Priority]()),
	}
}

func stringProp(description string) map[string]any {
	return prop(map[string]any{"type": "string"}, description)
}

func stringsProp(description string) map[string]any {
	return prop(map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, description)
}

func enumProp(description string, values []string) map[string]any {
	return prop(map[string]any{"type": "string", "enum": values}, description)
}

func boolProp(description string) map[string]any {
	return prop(map[string]any{"type": "boolean"}, description)
}

// prop gives a property its description, or none when the name and type
// say it all.
func prop(schema map[string]any, description string) map[string]any {
	if description != "" {
		schema["description"] = description
	}
	return schema
}

// requestIDProp is the idempotency key every mutating tool takes, worded
// once.
func requestIDProp() map[string]any {
	return stringProp("Idempotency key; reuse it to retry.")
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// decodeArgs parses a tool's arguments strictly, so a misspelt argument is
// reported rather than silently ignored.
func decodeArgs(raw json.RawMessage, into any) error {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return usage("arguments: expected an object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return argsError(err, into)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return usage("arguments: expected one JSON object")
	}
	return nil
}

// duration parses an optional duration argument such as "30s" or "5m".
func duration(name, value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, usage("%s: %q is not a duration such as 30s or 5m", name, value)
	}
	return d, nil
}

// filterArgs are the filters ready and claim share.
type filterArgs struct {
	Projects     []string `json:"projects"`
	Kind         string   `json:"kind"`
	AssigneeKind string   `json:"assignee_kind"`
	Labels       []string `json:"labels"`
	MinPriority  string   `json:"min_priority"`
}

func (f *filterArgs) resolve(a *Execution) (projects []string, kind skiftv1.AssigneeKind, prio skiftv1.Priority, err error) {
	projects = f.Projects
	if len(projects) == 0 {
		projects = a.currentProjects()
	}
	if kind, err = parseEnum[skiftv1.AssigneeKind]("assignee_kind", f.AssigneeKind); err != nil {
		return nil, 0, 0, err
	}
	if prio, err = parseEnum[skiftv1.Priority]("min_priority", f.MinPriority); err != nil {
		return nil, 0, 0, err
	}
	return projects, kind, prio, nil
}

type pageArgs struct {
	PageSize  int32  `json:"page_size"`
	PageToken string `json:"page_token"`
}

func pageSchema(properties map[string]any) map[string]any {
	properties["page_size"] = map[string]any{"type": "integer"}
	properties["page_token"] = stringProp("")
	return properties
}

// toolset builds the tools over this server's client.
func (s *Execution) toolset() []*Tool {
	a := s
	c := s
	return []*Tool{
		{
			Name:        "search",
			Description: `Search node titles, bodies, results and comments. Ranked by text match only.`,
			InputSchema: objectSchema(pageSchema(map[string]any{
				"query":            stringProp(`websearch syntax: words, "a phrase", -excluded`),
				"project":          stringProp(""),
				"include_archived": boolProp(""),
				"view":             viewProp(skiftv1.View_VIEW_SUMMARY),
			}), "query"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Query           string `json:"query"`
					Project         string `json:"project"`
					IncludeArchived bool   `json:"include_archived"`
					View            string `json:"view"`
					pageArgs
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				if args.Query == "" {
					return nil, usage("query is required")
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_SUMMARY)
				if err != nil {
					return nil, err
				}
				project := args.Project
				if project == "" {
					var err error
					if project, err = a.currentProject(); err != nil {
						return nil, err
					}
				}
				return c.Graph.Search(ctx, &skiftv1.SearchRequest{
					Query: args.Query, Project: project, IncludeArchived: args.IncludeArchived,
					PageSize: args.PageSize, PageToken: args.PageToken, View: view,
				})
			},
		},
		{
			Name:        "show_node",
			Description: `Show one node. Its predecessors' results come from inputs.`,
			InputSchema: objectSchema(map[string]any{
				"ref":  stringProp(""),
				"view": viewProp(skiftv1.View_VIEW_FULL),
			}, "ref"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Ref  string `json:"ref"`
					View string `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				project, ref, err := a.nodeArg(args.Ref)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_FULL)
				if err != nil {
					return nil, err
				}
				return c.Graph.GetNode(ctx, &skiftv1.GetNodeRequest{Project: project, Node: ref, View: view})
			},
		},
		{
			Name:        "inputs",
			Description: `Read the results of the nodes this one depends on. Call it after claiming, before working.`,
			InputSchema: objectSchema(map[string]any{
				"ref":  stringProp(""),
				"view": viewProp(skiftv1.View_VIEW_FULL),
			}, "ref"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Ref  string `json:"ref"`
					View string `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				project, ref, err := a.nodeArg(args.Ref)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_FULL)
				if err != nil {
					return nil, err
				}
				return c.Graph.GetInputs(ctx, &skiftv1.GetInputsRequest{Project: project, Node: ref, View: view})
			},
		},
		{
			Name:        "node_list",
			Description: `List nodes, filtered. Says nothing about readiness; ready does.`,
			InputSchema: objectSchema(pageSchema(map[string]any{
				"projects":      stringsProp(""),
				"status":        enumProp("", enumChoices[skiftv1.Status]()),
				"kind":          stringProp(""),
				"assignee_kind": enumProp("", enumChoices[skiftv1.AssigneeKind]()),
				"labels":        stringsProp("Nodes carrying all of them."),
				"parent":        stringProp(""),
				"held":          boolProp("Only parked nodes, which ready leaves out."),
				"view":          viewProp(skiftv1.View_VIEW_SUMMARY),
			})),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Projects     []string `json:"projects"`
					Status       string   `json:"status"`
					Kind         string   `json:"kind"`
					AssigneeKind string   `json:"assignee_kind"`
					Labels       []string `json:"labels"`
					Parent       string   `json:"parent"`
					Held         bool     `json:"held"`
					View         string   `json:"view"`
					pageArgs
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				projects := args.Projects
				if len(projects) == 0 {
					projects = a.currentProjects()
				}
				status, err := parseEnum[skiftv1.Status]("status", args.Status)
				if err != nil {
					return nil, err
				}
				assigneeKind, err := parseEnum[skiftv1.AssigneeKind]("assignee_kind", args.AssigneeKind)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_SUMMARY)
				if err != nil {
					return nil, err
				}
				filter := &skiftv1.NodeFilter{
					Projects: projects, Status: status, AssigneeKind: assigneeKind,
					Labels: args.Labels, Parent: args.Parent, Held: args.Held,
				}
				if args.Kind != "" {
					filter.Kinds = []string{args.Kind}
				}
				return c.Graph.ListNodes(ctx, &skiftv1.ListNodesRequest{
					Filter: filter, PageSize: args.PageSize, PageToken: args.PageToken, View: view,
				})
			},
		},
		{
			Name:        "explain",
			Description: `Say why a node is not ready. No reasons means it is ready.`,
			InputSchema: objectSchema(map[string]any{
				"ref": stringProp(""),
			}, "ref"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Ref string `json:"ref"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				project, ref, err := a.nodeArg(args.Ref)
				if err != nil {
					return nil, err
				}
				return c.Graph.Explain(ctx, &skiftv1.ExplainRequest{Project: project, Node: ref})
			},
		},
		{
			Name: "apply_patch",
			Description: `Apply operations atomically, all or none. Name a node as #7, slug#7,
org/slug#7, or an alias a create_node declared earlier:

{"ops": [{"create_node": {"alias": "a", "title": "Spike"}}, {"create_node": {"title": "Build", "blocked_by": ["a"]}}]}

add_edge from A to B: A must finish before B is ready. A node with open
children is never ready. Pass lease_id to touch a leased node.`,
			InputSchema: objectSchema(map[string]any{
				"ops":        opsProperty(),
				"project":    stringProp(""),
				"lease_id":   stringProp(""),
				"request_id": requestIDProp(),
				"view":       viewProp(skiftv1.View_VIEW_REFS),
			}, "ops"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				view, rest, err := splitView(raw, skiftv1.View_VIEW_REFS)
				if err != nil {
					return nil, err
				}
				req := &skiftv1.ApplyPatchRequest{}
				if err := codec.Unmarshal(rest, req); err != nil {
					return nil, decodeUsage(err)
				}
				req.View = view
				if len(req.GetOps()) == 0 {
					return nil, usage("ops is required and must hold at least one operation")
				}
				if req.GetProject() == "" {
					project, err := a.project()
					if err != nil {
						return nil, err
					}
					req.Project = project
				}
				req.RequestId = s.requestID(req.GetRequestId())
				req.LeaseId = s.leaseOr(req.GetLeaseId())
				return s.apply(ctx, req)
			},
		},
		{
			Name:        "ready",
			Description: `List ready nodes, most urgent first, without claiming. When empty, hold_blockers names the holds in the way.`,
			InputSchema: objectSchema(pageSchema(func() map[string]any {
				props := filterSchema()
				props["view"] = viewProp(skiftv1.View_VIEW_SUMMARY)
				return props
			}())),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					filterArgs
					pageArgs
					View string `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				projects, kind, prio, err := args.resolve(a)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_SUMMARY)
				if err != nil {
					return nil, err
				}
				filter := &skiftv1.NodeFilter{Projects: projects, AssigneeKind: kind, Labels: args.Labels, MinPriority: prio}
				if args.Kind != "" {
					filter.Kinds = []string{args.Kind}
				}
				return c.Work.Ready(ctx, &skiftv1.ReadyRequest{
					Filter: filter, PageSize: args.PageSize, PageToken: args.PageToken, View: view,
				})
			},
		},
		{
			Name: "claim",
			Description: `Claim the most urgent ready node matching the filters, under a lease.
Every later write to that node must carry its lease_id. Filter
assignee_kind agent: a user node is a gate only a person may take.` + s.leaseLifetime(),
			InputSchema: objectSchema(func() map[string]any {
				props := filterSchema()
				props["request_id"] = requestIDProp()
				props["wait"] = stringProp("Block up to this long for work, such as 30s.")
				props["ttl"] = stringProp("Such as 15m.")
				props["agent_ref"] = stringProp("Where the attempt runs, for placement affinity.")
				return props
			}()),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string `json:"request_id"`
					filterArgs
					Wait     string `json:"wait"`
					TTL      string `json:"ttl"`
					AgentRef string `json:"agent_ref"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				projects, kind, prio, err := args.resolve(a)
				if err != nil {
					return nil, err
				}
				wait, err := duration("wait", args.Wait)
				if err != nil {
					return nil, err
				}
				ttl, err := duration("ttl", args.TTL)
				if err != nil {
					return nil, err
				}
				agentRef := args.AgentRef
				if agentRef == "" {
					agentRef = s.AgentRef
				}
				filter := &skiftv1.NodeFilter{Projects: projects, AssigneeKind: kind, Labels: args.Labels, MinPriority: prio}
				if args.Kind != "" {
					filter.Kinds = []string{args.Kind}
				}
				req := &skiftv1.ClaimNextRequest{
					RequestId: s.requestID(args.RequestID), Filter: filter,
					Harness: s.Harness, AgentRef: agentRef, SessionRef: s.SessionRef,
				}
				if ttl > 0 {
					req.Ttl = durationpb.New(ttl)
				}
				res, err := claimNext(ctx, c, req, wait)
				if err != nil {
					return nil, err
				}
				if res.GetLease() != nil {
					s.hold(res.GetLease(), res.GetNode())
				}
				return res, nil
			},
		},
		{
			Name:        "heartbeat",
			Description: s.heartbeatDescription(),
			InputSchema: objectSchema(map[string]any{
				"request_id": requestIDProp(),
				"lease_id":   stringProp(""),
				"ttl":        stringProp("Such as 15m."),
			}),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string `json:"request_id"`
					LeaseID   string `json:"lease_id"`
					TTL       string `json:"ttl"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				leaseID, err := s.requireLease(args.LeaseID)
				if err != nil {
					return nil, err
				}
				ttl, err := duration("ttl", args.TTL)
				if err != nil {
					return nil, err
				}
				req := &skiftv1.HeartbeatRequest{RequestId: s.requestID(args.RequestID), LeaseId: leaseID}
				if ttl > 0 {
					req.Ttl = durationpb.New(ttl)
				}
				return c.Work.Heartbeat(ctx, req)
			},
		},
		{
			Name:        "release",
			Description: `End a lease without completing its node.`,
			InputSchema: objectSchema(map[string]any{
				"request_id": requestIDProp(),
				"lease_id":   stringProp(""),
				"reason": enumProp("", shortNames(
					skiftv1.ReleaseReason_RELEASE_REASON_GATE,
					skiftv1.ReleaseReason_RELEASE_REASON_CRASH,
					skiftv1.ReleaseReason_RELEASE_REASON_BUDGET,
					skiftv1.ReleaseReason_RELEASE_REASON_PREEMPTED,
				)),
				"detail": stringProp(""),
			}, "reason"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string `json:"request_id"`
					LeaseID   string `json:"lease_id"`
					Reason    string `json:"reason"`
					Detail    string `json:"detail"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				reason, err := parseEnum[skiftv1.ReleaseReason]("reason", args.Reason)
				if err != nil {
					return nil, err
				}
				if reason == skiftv1.ReleaseReason_RELEASE_REASON_UNSPECIFIED {
					return nil, usage("reason is required: gate, crash, budget, or preempted")
				}
				leaseID, err := s.requireLease(args.LeaseID)
				if err != nil {
					return nil, err
				}
				res, err := c.Work.Release(ctx, &skiftv1.ReleaseRequest{
					RequestId: s.requestID(args.RequestID), LeaseId: leaseID, Reason: reason, Detail: args.Detail,
				})
				if err != nil {
					return nil, err
				}
				s.forget(leaseID)
				return res, nil
			},
		},
		{
			Name:        "complete",
			Description: `Complete a node and release its lease. Dependent nodes read the result: say what was produced and where.`,
			InputSchema: objectSchema(map[string]any{
				"request_id": requestIDProp(),
				"ref":        stringProp(""),
				"result":     stringProp("Markdown."),
				"lease_id":   stringProp(""),
				"view":       viewProp(skiftv1.View_VIEW_REFS),
			}, "ref", "result"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string `json:"request_id"`
					Ref       string `json:"ref"`
					Result    string `json:"result"`
					LeaseID   string `json:"lease_id"`
					View      string `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				ref, err := parseRef(args.Ref)
				if err != nil {
					return nil, err
				}
				project, err := a.projectFor(ref)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_REFS)
				if err != nil {
					return nil, err
				}
				return s.apply(ctx, &skiftv1.ApplyPatchRequest{
					RequestId: s.requestID(args.RequestID), Project: project, LeaseId: s.leaseOr(args.LeaseID),
					Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_CompleteNode{CompleteNode: &skiftv1.CompleteNodeOp{
						Node: ref.String(), Result: &skiftv1.Result{Body: args.Result},
					}}}},
					View: view,
				})
			},
		},
		{
			Name:        "comment",
			Description: `Comment on a node: progress, a question, a finding. Not the result.`,
			InputSchema: objectSchema(map[string]any{
				"request_id":  requestIDProp(),
				"ref":         stringProp(""),
				"body":        stringProp("Markdown."),
				"in_reply_to": stringProp("Comment id."),
				"lease_id":    stringProp(""),
				"view":        viewProp(skiftv1.View_VIEW_REFS),
			}, "ref", "body"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string `json:"request_id"`
					Ref       string `json:"ref"`
					Body      string `json:"body"`
					InReplyTo string `json:"in_reply_to"`
					LeaseID   string `json:"lease_id"`
					View      string `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				ref, err := parseRef(args.Ref)
				if err != nil {
					return nil, err
				}
				project, err := a.projectFor(ref)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_REFS)
				if err != nil {
					return nil, err
				}
				return s.apply(ctx, &skiftv1.ApplyPatchRequest{
					RequestId: s.requestID(args.RequestID), Project: project, LeaseId: s.leaseOr(args.LeaseID),
					Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_AddComment{AddComment: &skiftv1.AddCommentOp{
						Node: ref.String(), Body: args.Body, InReplyTo: args.InReplyTo,
					}}}},
					View: view,
				})
			},
		},
		{
			Name:        "entry_set",
			Description: `Set a JSON value under a namespace and key on a node. Needs no lease; an equal value is a no-op. An agent may change only the entries it wrote.`,
			InputSchema: objectSchema(map[string]any{
				"ref":        stringProp(""),
				"namespace":  stringProp("Such as stead.ing/votes."),
				"key":        stringProp(""),
				"value":      map[string]any{"description": "Any JSON but null."},
				"request_id": requestIDProp(),
				"view":       viewProp(skiftv1.View_VIEW_REFS),
			}, "ref", "namespace", "key", "value"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string          `json:"request_id"`
					Ref       string          `json:"ref"`
					Namespace string          `json:"namespace"`
					Key       string          `json:"key"`
					Value     json.RawMessage `json:"value"`
					View      string          `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				ref, err := parseRef(args.Ref)
				if err != nil {
					return nil, err
				}
				project, err := a.projectFor(ref)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_REFS)
				if err != nil {
					return nil, err
				}
				var value *structpb.Value
				if len(args.Value) > 0 {
					value = &structpb.Value{}
					if err := value.UnmarshalJSON(args.Value); err != nil {
						return nil, usage("value: %v", err)
					}
				}
				return s.apply(ctx, &skiftv1.ApplyPatchRequest{
					RequestId: s.requestID(args.RequestID), Project: project,
					Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_SetEntry{SetEntry: &skiftv1.SetEntryOp{
						Node: ref.String(), Namespace: args.Namespace, Key: args.Key, Value: value,
					}}}},
					View: view,
				})
			},
		},
		{
			Name:        "entry_remove",
			Description: `Remove an entry from a node.`,
			InputSchema: objectSchema(map[string]any{
				"ref":        stringProp(""),
				"namespace":  stringProp(""),
				"key":        stringProp(""),
				"request_id": requestIDProp(),
				"view":       viewProp(skiftv1.View_VIEW_REFS),
			}, "ref", "namespace", "key"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					RequestID string `json:"request_id"`
					Ref       string `json:"ref"`
					Namespace string `json:"namespace"`
					Key       string `json:"key"`
					View      string `json:"view"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				ref, err := parseRef(args.Ref)
				if err != nil {
					return nil, err
				}
				project, err := a.projectFor(ref)
				if err != nil {
					return nil, err
				}
				view, err := parseView(args.View, skiftv1.View_VIEW_REFS)
				if err != nil {
					return nil, err
				}
				return s.apply(ctx, &skiftv1.ApplyPatchRequest{
					RequestId: s.requestID(args.RequestID), Project: project,
					Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_RemoveEntry{RemoveEntry: &skiftv1.RemoveEntryOp{
						Node: ref.String(), Namespace: args.Namespace, Key: args.Key,
					}}}},
					View: view,
				})
			},
		},
		{
			Name:        "entry_list",
			Description: `List a node's entries.`,
			InputSchema: objectSchema(pageSchema(map[string]any{
				"ref":       stringProp(""),
				"namespace": stringProp(""),
			}), "ref"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					pageArgs
					Ref       string `json:"ref"`
					Namespace string `json:"namespace"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				project, ref, err := a.nodeArg(args.Ref)
				if err != nil {
					return nil, err
				}
				return c.Graph.ListEntries(ctx, &skiftv1.ListEntriesRequest{
					Project: project, Node: ref, Namespace: args.Namespace, PageSize: args.PageSize, PageToken: args.PageToken,
				})
			},
		},
		{
			Name:        "hold",
			Description: `Park a node and everything under it, or release it. Only a user may.`,
			InputSchema: objectSchema(map[string]any{
				"node":       stringProp(""),
				"reason":     stringProp("Why, and what would lift it."),
				"release":    boolProp(""),
				"request_id": requestIDProp(),
			}, "node", "reason"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Node      string `json:"node"`
					Reason    string `json:"reason"`
					Release   bool   `json:"release"`
					RequestID string `json:"request_id"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				ref, err := parseRef(args.Node)
				if err != nil {
					return nil, err
				}
				project, err := a.projectFor(ref)
				if err != nil {
					return nil, err
				}
				return c.Graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
					RequestId: s.requestID(args.RequestID), Project: project,
					Ops:  []*skiftv1.PatchOp{holdOp(ref.String(), args.Reason, args.Release)},
					View: skiftv1.View_VIEW_SUMMARY,
				})
			},
		},
		{
			Name:        "focus",
			Description: `Park everything outside a keep-set, or release that sweep. Only a user may.`,
			InputSchema: objectSchema(map[string]any{
				"keep":       stringsProp("Project slugs, or with project, its node references."),
				"project":    stringProp(""),
				"reason":     stringProp(""),
				"release":    boolProp(""),
				"group":      stringProp(""),
				"request_id": requestIDProp(),
			}, "reason"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Keep      []string `json:"keep"`
					Project   string   `json:"project"`
					Reason    string   `json:"reason"`
					Release   bool     `json:"release"`
					Group     string   `json:"group"`
					RequestID string   `json:"request_id"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				if args.Release {
					return c.Graph.ClearFocus(ctx, &skiftv1.ClearFocusRequest{
						RequestId: s.requestID(args.RequestID), Project: args.Project,
						Group: args.Group, Reason: args.Reason,
					})
				}
				return c.Graph.Focus(ctx, &skiftv1.FocusRequest{
					RequestId: s.requestID(args.RequestID), Project: args.Project,
					Keep: args.Keep, Reason: args.Reason,
				})
			},
		},
		{
			Name:        "project_list",
			Description: `List the projects you may read, most recently active first.`,
			InputSchema: objectSchema(pageSchema(map[string]any{
				"include_archived": boolProp(""),
			})),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					IncludeArchived bool `json:"include_archived"`
					pageArgs
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				return c.Graph.ListProjects(ctx, &skiftv1.ListProjectsRequest{
					IncludeArchived: args.IncludeArchived, PageSize: args.PageSize, PageToken: args.PageToken,
				})
			},
		},
		{
			Name:        "project_show",
			Description: `Show one project.`,
			InputSchema: objectSchema(map[string]any{
				"project": stringProp(""),
			}),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Project string `json:"project"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				project := args.Project
				if project == "" {
					var err error
					if project, err = a.project(); err != nil {
						return nil, err
					}
				}
				return c.Graph.GetProject(ctx, &skiftv1.GetProjectRequest{Project: project})
			},
		},
		{
			Name:        "project_create",
			Description: `Create a project. Check project_list first, and use the slug the response returns.`,
			InputSchema: objectSchema(map[string]any{
				"title":      stringProp(""),
				"slug":       stringProp("Defaults to one derived from the title."),
				"priority":   enumProp("", enumChoices[skiftv1.Priority]()),
				"vcs_url":    stringProp(""),
				"request_id": requestIDProp(),
			}, "title"),
			call: func(ctx context.Context, raw json.RawMessage) (proto.Message, error) {
				var args struct {
					Title     string `json:"title"`
					Slug      string `json:"slug"`
					Priority  string `json:"priority"`
					VCSURL    string `json:"vcs_url"`
					RequestID string `json:"request_id"`
				}
				if err := decodeArgs(raw, &args); err != nil {
					return nil, err
				}
				if args.Title == "" {
					return nil, usage("title is required")
				}
				prio, err := parseEnum[skiftv1.Priority]("priority", args.Priority)
				if err != nil {
					return nil, err
				}
				return c.Graph.CreateProject(ctx, &skiftv1.CreateProjectRequest{
					RequestId: s.requestID(args.RequestID), Title: args.Title, Slug: args.Slug, Priority: prio, VcsUrl: args.VCSURL,
				})
			},
		},
	}
}

// leaseLifetime ends the claim description for a transport that leaves
// renewing and releasing a lease to its caller.
func (s *Execution) leaseLifetime() string {
	if s.Leases != nil {
		return ""
	}
	return ` Heartbeat before expiry and release or complete it yourself: a
disconnect does neither.`
}

// heartbeatDescription says when to renew: always, unless the transport
// renews the leases it claims.
func (s *Execution) heartbeatDescription() string {
	if s.Leases != nil {
		return `Renew a lease claimed elsewhere, or change its TTL. This session's leases renew themselves.`
	}
	return `Renew a lease before it expires; nothing renews it for you. Use a fresh request_id per renewal.`
}

// apply sends one patch. A held lease whose node the patch closed is
// forgotten: the server released it with the patch.
func (s *Execution) apply(ctx context.Context, req *skiftv1.ApplyPatchRequest) (proto.Message, error) {
	res, err := s.Graph.ApplyPatch(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.GetLeaseId() != "" {
		for _, h := range s.heldLeases() {
			if h.ID != req.GetLeaseId() {
				continue
			}
			for _, n := range res.GetNodes() {
				if n.GetReference() == h.Ref && n.GetStatus() != skiftv1.Status_STATUS_OPEN {
					s.forget(h.ID)
				}
			}
		}
	}
	return res, nil
}

// leaseOr returns id, or the one lease this session holds when id is empty
// and exactly one is held. With none or several, the request goes without
// one and the server decides whether that matters.
func (s *Execution) leaseOr(id string) string {
	if id != "" {
		return id
	}
	if held := s.heldLeases(); len(held) == 1 {
		return held[0].ID
	}
	return ""
}

// requireLease is leaseOr for the tools that cannot proceed without one.
func (s *Execution) requireLease(id string) (string, error) {
	if id = s.leaseOr(id); id != "" {
		return id, nil
	}
	held := s.heldLeases()
	if len(held) == 0 {
		return "", usage("lease_id is required: this session holds no lease to default to")
	}
	ids := make([]string, 0, len(held))
	for _, h := range held {
		ids = append(ids, h.ID)
	}
	return "", usage("lease_id is required: this session holds %d leases (%s)", len(held), strings.Join(ids, ", "))
}
