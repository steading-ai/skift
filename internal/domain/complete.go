package domain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/steading-ai/skift/internal/store"
)

// Completion carries the result: a markdown body under the size cap, plus
// the artifacts the work produced. Results and artifacts of a node's
// blocking predecessors are what a downstream agent assembles its context
// from, which is what makes graph resume possible. See Completion and
// results, and Artifact, in docs/domain-model.md.

// Errors a complete_node is rejected with. A body over its ceiling is a
// [*LimitError]; see limits.go. Its artifacts are rejected as an
// attach_artifact would reject them; see artifact.go.
var (
	// ErrResultRequired: a completion carries a result body, since the
	// result is what downstream reads.
	ErrResultRequired = errors.New("a completion needs a result body")
	// ErrBlocked: a node is not done while a `blocks` edge into it is
	// unsatisfied. The error wrapping it names the node and its blockers.
	ErrBlocked = errors.New("an unsatisfied blocker keeps the node open")
)

// CompleteNode moves an open node to done with the result it produced.
// The node must be open with every `blocks` edge into it satisfied, whoever
// asks: holding the lease does not let a worker finish past its own gate. A
// leased node is fenced like any other write: the
// patch must carry the node's current lease, so a worker whose lease was
// reclaimed cannot land a late result.
type CompleteNode struct {
	// Node is a node reference.
	Node string `json:"node"`
	// Result is what the work produced.
	Result NodeResult `json:"result"`
}

// NodeResult is what completing a node produces: a markdown summary and
// zero or more artifacts.
type NodeResult struct {
	// Body is markdown under [Limits.ResultBytes]. Required.
	Body string `json:"body"`
	// Artifacts are outputs beyond text, attached to the node on
	// completion.
	Artifacts []Artifact `json:"artifacts,omitempty"`
}

// validate rejects a completion that cannot be applied however the graph
// stands: no body, a body over its ceiling, an invalid artifact, or two
// artifacts of one name.
func (c *CompleteNode) validate(l Limits) error {
	r := c.Result
	if r.Body == "" {
		return ErrResultRequired
	}
	if err := exceeded(LimitResultBytes, int64(len(r.Body)), int64(l.ResultBytes)); err != nil {
		return err
	}
	names := map[string]bool{}
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		if err := a.validate(l); err != nil {
			return fmt.Errorf("artifact %d: %w", i, err)
		}
		if names[a.Name] {
			return fmt.Errorf("artifact %q: named twice in one result", a.Name)
		}
		names[a.Name] = true
	}
	return nil
}

// Completed is what a complete_node event records as its after: the node
// as done, the result row, and the artifacts attached with it. The result
// travels on the event so the log reconstructs what the node produced,
// not only that it did.
type Completed struct {
	Node      store.Node       `json:"node"`
	Result    store.Result     `json:"result"`
	Artifacts []StoredArtifact `json:"artifacts"`
}

func (a *applier) completeNode(ctx context.Context, op *CompleteNode) error {
	resolved, err := a.resolver.Resolve(ctx, op.Node)
	if err != nil {
		return err
	}
	if err := a.fence(ctx, resolved.ID); err != nil {
		return err
	}
	before, err := a.tx.GetNode(ctx, store.GetNodeParams{OrgID: a.orgID, ID: resolved.ID})
	if err != nil {
		return fmt.Errorf("read node %s: %w", op.Node, err)
	}
	if before.Status != "open" {
		return fmt.Errorf("node %s is %s: %w", op.Node, before.Status, ErrStatusConflict)
	}
	if err := a.unblocked(ctx, before.ID, op.Node); err != nil {
		return err
	}
	if err := a.uniqueArtifactNames(ctx, before.ID, op.Result.Artifacts); err != nil {
		return err
	}

	after, err := a.tx.SetNodeStatus(ctx, store.SetNodeStatusParams{OrgID: a.orgID, ID: before.ID, Status: "done"})
	if err != nil {
		return fmt.Errorf("%s %s: %w", OpCompleteNode, op.Node, err)
	}
	result, err := a.tx.CreateResult(ctx, store.CreateResultParams{
		ID: newULID(), OrgID: a.orgID, NodeID: after.ID, Body: op.Result.Body, CompletedBy: a.actor.PrincipalID,
	})
	if err != nil {
		return fmt.Errorf("record result of %s: %w", op.Node, err)
	}
	artifacts := make([]StoredArtifact, 0, len(op.Result.Artifacts))
	for i := range op.Result.Artifacts {
		stored, err := a.attach(ctx, after.ID, &op.Result.Artifacts[i])
		if err != nil {
			return err
		}
		artifacts = append(artifacts, stored)
	}
	a.record(after)
	if err := a.event(ctx, OpCompleteNode, after.ID, after.ProjectID, nil, before, Completed{Node: after, Result: result, Artifacts: artifacts}); err != nil {
		return err
	}
	// The attempt is over, so its lease ends with the patch rather than at
	// expiry.
	a.releaseLease(after, ReleaseComplete)
	return nil
}

// unblocked rejects the completion of a node that still waits on a
// predecessor. It reads the edges as the patch has left them, so one patch
// may complete a blocker and then the node it blocked.
func (a *applier) unblocked(ctx context.Context, nodeID, ref string) error {
	blockers, err := a.tx.UnsatisfiedBlockersOf(ctx, a.orgID, nodeID)
	if err != nil {
		return err
	}
	if len(blockers) == 0 {
		return nil
	}
	why := make([]string, len(blockers))
	for i := range blockers {
		why[i] = blockedBy(&blockers[i]).String()
	}
	next := a.nextStep(blockers)
	return fmt.Errorf("node %s cannot be completed: %s%s: %w", ref, strings.Join(why, "; "), next, ErrBlocked)
}

// nextStep is what a refused completion tells its caller to do. A dropped
// gate comes first, since waiting cannot clear it and an agent may not remove
// its edge. Every sentence but the holder's avoids "lease" (and so
// "release"), "fence", "expired" and "stale": mill reads a failed
// precondition containing one as a lost lease.
func (a *applier) nextStep(blockers []store.Node) string {
	user := a.actor.PrincipalKind == "user"
	gated := slices.ContainsFunc(blockers, func(b store.Node) bool { return blockedBy(&b).Gate })
	switch {
	case slices.ContainsFunc(blockers, func(b store.Node) bool { return blockedBy(&b).Permanent }):
		if user {
			return "; nobody will answer a dropped gate, so remove the edge"
		}
		if a.lease == nil {
			return "; nobody will answer a dropped gate, so ask a user to remove the edge or reopen the gate"
		}
		return "; nobody will answer a dropped gate, so comment what you found on this node and ask a user to remove the edge or reopen the gate"
	case gated && a.lease != nil:
		return "; comment what you need on it and release your lease with reason gate"
	case gated && !user:
		return "; only a user can complete a gate or remove its edge, so ask one to"
	}
	return "; remove the edge, or complete what blocks it, in this patch or before it"
}
