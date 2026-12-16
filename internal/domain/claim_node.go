package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/steading-ai/skift/internal/policy"
	"github.com/steading-ai/skift/internal/store"
)

// ClaimNodeRequest asks for one named node, claimed. Its JSON form is what
// the idempotency hash is taken over, so a request id covers the node.
type ClaimNodeRequest struct {
	// RequestID is the client-supplied idempotency key.
	RequestID string `json:"request_id"`
	// Project is what a bare `#7` in Node resolves in: a slug, `org/slug`,
	// or an id. Empty when Node carries its own.
	Project string `json:"project,omitempty"`
	// Node is the reference of the node to claim.
	Node string `json:"node"`
	// TTL, Harness, AgentRef and SessionRef are as in [ClaimRequest].
	TTL        time.Duration `json:"ttl,omitempty"`
	Harness    string        `json:"harness"`
	AgentRef   string        `json:"agent_ref"`
	SessionRef string        `json:"session_ref,omitempty"`
}

func (r ClaimNodeRequest) validate(actor Actor) error {
	if r.RequestID == "" {
		return ErrNoRequestID
	}
	if err := actor.validate(); err != nil {
		return err
	}
	if r.TTL < 0 {
		return ErrNegativeDuration
	}
	return nil
}

// NotClaimableError refuses a claim on a node that is not ready, carrying
// what [Service.Explain] answers for it. Its Reasons are never empty.
type NotClaimableError struct {
	*Explained
}

func (e *NotClaimableError) Error() string {
	reasons := make([]string, len(e.Reasons))
	for i, r := range e.Reasons {
		reasons[i] = r.String()
	}
	return fmt.Sprintf("%s cannot be claimed: %s", e.Derived[e.Node.ID].Ref, strings.Join(reasons, "; "))
}

// ClaimNode claims the node req names, or nothing: it never selects
// another. The node must be ready, as for [Claim], and a node that is not
// is refused with a [*NotClaimableError] rather than waited for.
//
// The node's row is waited for, not skipped, so a claimant that arrives
// during another write to the node is answered from what that write left.
// It holds no lease while it waits; see the Lock order section of
// docs/domain-model.md.
//
// A request id seen before with the same content returns the stored
// [Claimed] with Replayed set. A refusal stores nothing, so the same
// request may succeed later.
func ClaimNode(ctx context.Context, s *store.Store, pol *policy.Bundle, orgID string, actor Actor, req ClaimNodeRequest) (*Claimed, error) {
	if err := req.validate(actor); err != nil {
		return nil, err
	}
	hash, err := requestHash(req)
	if err != nil {
		return nil, err
	}
	return retryClaim(ctx, s, orgID, actor, req.RequestID, func(ctx context.Context, tx store.Tx) (*Claimed, error) {
		claimed, replayed, err := withRequest(ctx, tx, orgID, req.RequestID, hash, func(ctx context.Context) (*Claimed, error) {
			return claimNodeOnce(ctx, tx, pol, orgID, actor, req)
		})
		if err != nil {
			return nil, err
		}
		claimed.Replayed = replayed
		return claimed, nil
	})
}

// claimNodeOnce is one attempt at the claim inside tx.
func claimNodeOnce(ctx context.Context, tx store.Tx, pol *policy.Bundle, orgID string, actor Actor, req ClaimNodeRequest) (*Claimed, error) {
	resolved, err := resolveNode(ctx, tx, orgID, req.Project, req.Node)
	if err != nil {
		return nil, err
	}
	if err := tx.LockNode(ctx, store.LockNodeParams{OrgID: orgID, ID: resolved.ID}); err != nil {
		return nil, fmt.Errorf("lock node %s: %w", resolved.ID, err)
	}
	node, err := tx.GetNode(ctx, store.GetNodeParams{OrgID: orgID, ID: resolved.ID})
	if err != nil {
		return nil, fmt.Errorf("read node %s: %w", resolved.ID, err)
	}
	r := &recorder{tx: tx, orgID: orgID, actor: actor, policy: pol, request: &req.RequestID}
	claimed, err := r.leaseLocked(ctx, node, store.CreateLeaseParams{
		Harness: req.Harness, AgentRef: req.AgentRef, SessionRef: optional(req.SessionRef),
		ExpiresAt: time.Now().Add(boundTTL(req.TTL)),
	})
	if !errors.Is(err, errClaimLost) {
		return claimed, err
	}
	why, explainErr := explainDerived(ctx, tx, orgID, node.ID)
	if explainErr != nil {
		return nil, explainErr
	}
	if why.Ready() {
		// What kept the node back cleared between the two looks at it, so
		// the claim restarts rather than refusing without a reason.
		return nil, err
	}
	return nil, &NotClaimableError{Explained: why}
}
