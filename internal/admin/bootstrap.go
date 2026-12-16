package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/ulid"
)

// No RPC creates an organization, a principal, or an identity: a caller
// has to be one before it can call anything. Bootstrap is the one write
// that starts from nothing, run by a person or an installer against the
// database directly, before the service has anyone to serve.

// The identity schemes of a caller on the unix socket and on the tailnet.
// Both are spelled here rather than imported from the server package,
// which admin does not depend on.
const (
	bootstrapScheme    = "unix"
	bootstrapTailscale = "tailscale"
)

// The kinds of principal bootstrap creates. A service principal is not
// among them: nothing in a deployment needs one before the service is up.
const (
	KindUser         = "user"
	KindAgent        = "agent"
	KindOrchestrator = "orchestrator"
)

// BootstrapKinds are the kinds bootstrap accepts, the default first.
var BootstrapKinds = []string{KindUser, KindAgent, KindOrchestrator}

// bootstrapLock is the advisory lock key two bootstraps of one database
// serialize on, so that a race creates one organization rather than two
// carrying the same name.
const bootstrapLock = 0x736b6966740001 // "skift" then 1

// ErrIdentityElsewhere is returned when the identity bootstrap would bind
// already belongs to a principal of another organization. Bootstrap does
// not move it; that is a decision for a person.
var ErrIdentityElsewhere = errors.New("identity belongs to a principal of another organization")

// ErrIdentityHeld is returned when the tailscale identity bootstrap would
// bind to the uid's principal already belongs to a different principal.
// Bootstrap does not move it either.
var ErrIdentityHeld = errors.New("identity belongs to another principal")

// ErrUnsupportedKind is returned when the kind is not one bootstrap
// creates.
var ErrUnsupportedKind = errors.New("kind must be one of " + strings.Join(BootstrapKinds, ", "))

// ErrKindMismatch is returned when the unix identity already belongs to a
// principal of a kind other than the one asked for. Bootstrap never
// changes a principal's kind, and never reports a principal of the wrong
// kind as found.
var ErrKindMismatch = errors.New("identity belongs to a principal of another kind")

// ErrOrganizationRequired is returned when an agent or an orchestrator is
// bootstrapped into an organization that does not exist yet. The first
// principal of an organization is a user: only a user can complete a gate
// or place a hold, so an organization without one has nobody to answer
// them.
var ErrOrganizationRequired = errors.New("organization does not exist; bootstrap its first user before any other principal")

// BootstrapParams names what the first organization and its first
// principal are.
type BootstrapParams struct {
	// OrgName is the organization's name. An organization carrying it
	// already is adopted; otherwise one is created.
	OrgName string
	// UID is the numeric unix user id the socket will report for the
	// principal. A principal holding it already is adopted.
	UID uint32
	// TailscaleNode, when set, is the stable id of a tailnet node the same
	// principal is reached from, which the tailnet transport reports for
	// it. It is bound to the principal the uid resolves to; a node already
	// bound there is adopted.
	TailscaleNode string
	// Kind is the kind of the principal, one of [BootstrapKinds]. Empty
	// means a user. A principal already holding the uid must be of this
	// kind, or bootstrap refuses with [ErrKindMismatch].
	Kind string
}

// Bootstrapped is what [Bootstrap] left in the database, whether it
// created it or found it there.
type Bootstrapped struct {
	Organization BootstrappedOrganization `json:"organization"`
	Principal    BootstrappedPrincipal    `json:"principal"`
}

// BootstrappedOrganization is the organization the principal belongs to.
type BootstrappedOrganization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Created is whether this run created it, as opposed to finding it.
	Created bool `json:"created"`
}

// BootstrappedPrincipal is the principal bound to the unix identity.
type BootstrappedPrincipal struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Identities are the scheme and value pairs the transports resolve to
	// it: the unix one always, the tailscale one when a node was given.
	Identities []BootstrappedIdentity `json:"identities"`
	// Created is whether this run created it, as opposed to finding it.
	Created bool `json:"created"`
}

// BootstrappedIdentity is one row of principal_identities.
type BootstrappedIdentity struct {
	Scheme string `json:"scheme"`
	Value  string `json:"value"`
	// Created is whether this run bound it, as opposed to finding it.
	Created bool `json:"created"`
}

// Bootstrap ensures the database holds an organization named
// params.OrgName and, in it, a principal of params.Kind (a user by
// default) that a caller with unix uid
// params.UID resolves to, and that a caller from tailnet node
// params.TailscaleNode, when one is given, resolves to as well. It is
// idempotent: a second run with the same
// arguments changes nothing and reports the rows the first left, so an
// installer can run it without knowing whether it has run before. Two
// runs at once serialize on an advisory lock and reach the same result.
//
// An identity held by a principal of another organization is not moved:
// that fails with [ErrIdentityElsewhere] and the transaction rolls back.
// Nor is a tailscale identity held by any other principal; that fails with
// [ErrIdentityHeld].
//
// The kind is part of what is found. A uid held by a principal of another
// kind fails with [ErrKindMismatch], which is also how a uid that is a
// person's refuses to bind a worker's tailnet node to the person. An agent
// or an orchestrator needs an organization to join, so one that would have
// to create it fails with [ErrOrganizationRequired].
func Bootstrap(ctx context.Context, s *store.Store, params BootstrapParams) (Bootstrapped, error) {
	if params.OrgName == "" {
		return Bootstrapped{}, errors.New("bootstrap: an organization name is required")
	}
	kind := params.Kind
	if kind == "" {
		kind = KindUser
	}
	if !slices.Contains(BootstrapKinds, kind) {
		return Bootstrapped{}, fmt.Errorf("bootstrap: kind %q: %w", params.Kind, ErrUnsupportedKind)
	}
	identity := BootstrappedIdentity{Scheme: bootstrapScheme, Value: strconv.FormatUint(uint64(params.UID), 10)}
	var out Bootstrapped
	err := s.WithTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := tx.LockBootstrap(ctx, bootstrapLock); err != nil {
			return fmt.Errorf("lock bootstrap: %w", err)
		}

		org, err := tx.GetOrganizationByName(ctx, params.OrgName)
		switch {
		case errors.Is(err, store.ErrNoRows) && kind != KindUser:
			return fmt.Errorf("%q: %w", params.OrgName, ErrOrganizationRequired)
		case errors.Is(err, store.ErrNoRows):
			org, err = tx.CreateOrganization(ctx, store.CreateOrganizationParams{ID: ulid.New(), Name: params.OrgName})
			if err != nil {
				return fmt.Errorf("create organization: %w", err)
			}
			out.Organization.Created = true
		case err != nil:
			return fmt.Errorf("look up organization: %w", err)
		}
		out.Organization.ID, out.Organization.Name = org.ID, org.Name

		principal, err := tx.GetPrincipalByIdentity(ctx, store.GetPrincipalByIdentityParams{Scheme: identity.Scheme, Value: identity.Value})
		switch {
		case errors.Is(err, store.ErrNoRows):
			principal, err = tx.CreatePrincipal(ctx, store.CreatePrincipalParams{ID: ulid.New(), OrgID: org.ID, Kind: kind})
			if err != nil {
				return fmt.Errorf("create principal: %w", err)
			}
			if _, err := tx.AddPrincipalIdentity(ctx, store.AddPrincipalIdentityParams{
				OrgID: org.ID, ID: principal.ID, Scheme: identity.Scheme, Value: identity.Value,
			}); err != nil {
				return fmt.Errorf("bind identity: %w", err)
			}
			out.Principal.Created, identity.Created = true, true
		case err != nil:
			return fmt.Errorf("look up identity: %w", err)
		case principal.OrgID != org.ID:
			return fmt.Errorf("%s:%s: %w", identity.Scheme, identity.Value, ErrIdentityElsewhere)
		case principal.Kind != kind:
			return fmt.Errorf("%s:%s has a principal of kind %s, not %s: %w", identity.Scheme, identity.Value, principal.Kind, kind, ErrKindMismatch)
		}
		out.Principal.ID, out.Principal.Kind = principal.ID, principal.Kind
		out.Principal.Identities = append(out.Principal.Identities, identity)

		if params.TailscaleNode == "" {
			return nil
		}
		node := BootstrappedIdentity{Scheme: bootstrapTailscale, Value: params.TailscaleNode}
		holder, err := tx.GetPrincipalByIdentity(ctx, store.GetPrincipalByIdentityParams{Scheme: node.Scheme, Value: node.Value})
		switch {
		case errors.Is(err, store.ErrNoRows):
			if _, err := tx.AddPrincipalIdentity(ctx, store.AddPrincipalIdentityParams{
				OrgID: org.ID, ID: principal.ID, Scheme: node.Scheme, Value: node.Value,
			}); err != nil {
				return fmt.Errorf("bind tailscale identity: %w", err)
			}
			node.Created = true
		case err != nil:
			return fmt.Errorf("look up tailscale identity: %w", err)
		case holder.ID != principal.ID:
			return fmt.Errorf("%s:%s: %w", node.Scheme, node.Value, ErrIdentityHeld)
		}
		out.Principal.Identities = append(out.Principal.Identities, node)
		return nil
	})
	if err != nil {
		return Bootstrapped{}, err
	}
	return out, nil
}
