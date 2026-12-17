package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/steading-ai/skift/internal/store"
)

// An entry is structured data a consumer keeps on a node: a JSON value
// under a namespace and a key, attributed to the principal that wrote it.
// Skift stores entries and never interprets them; what a namespace means
// is the consumer's, declared on a project as a trait. See the Entries
// section of docs/domain-model.md and docs/adrs/019-entries-and-traits.md.
//
// A vote is a key in a set, not a number: each voter sets its own key, so
// two voters never conflict and the count is derived on read. Setting the
// value an entry already holds changes nothing and writes no event, so a
// retried vote is one vote.
//
// An entry changes neither its node's row nor its readiness, so writing
// one is not fenced by the node's lease, as an estimate is not. Whether a
// principal may write it is the policy's question, asked of the entry as
// it stood and as it would stand.

// Operation names, as written to events.op.
const (
	OpSetEntry    = "set_entry"
	OpRemoveEntry = "remove_entry"
)

// ReservedNamespacePrefix is the prefix of the namespaces skift keeps for
// itself. A namespace under it, or under a subdomain of it, is refused.
const ReservedNamespacePrefix = "skift.stead.ing"

// Bounds on an entry's namespace and key, from docs/adrs/019.
const (
	maxNamespacePrefix = 253
	maxNamespaceName   = 63
	maxDNSLabel        = 63
	maxEntryKeyBytes   = 256
)

// Errors an entry operation is rejected with. A value over its ceiling is
// a [*LimitError] naming [LimitEntryValueBytes]; see limits.go.
var (
	// ErrEntryNamespace: the namespace is not `<prefix>/<name>`.
	ErrEntryNamespace = errors.New("a namespace is <prefix>/<name>: a DNS subdomain of lowercase labels, then a name of at most 63 letters, digits, '-', '_' and '.', beginning and ending with a letter or digit")
	// ErrEntryNamespaceReserved: the namespace is skift's own.
	ErrEntryNamespaceReserved = errors.New("namespaces under " + ReservedNamespacePrefix + " are reserved for skift")
	// ErrEntryKey: the key is empty, too long, not UTF-8, or holds a
	// control character.
	ErrEntryKey = errors.New("a key is 1 to 256 bytes of UTF-8 with no control characters")
	// ErrEntryValueRequired: an entry is its value, and null is not one;
	// remove_entry is how an entry goes away.
	ErrEntryValueRequired = errors.New("an entry needs a value other than null; remove_entry removes one")
	// ErrEntryNotFound: the node holds no entry under the namespace and
	// key.
	ErrEntryNotFound = errors.New("entry not found")
	// ErrEntryContended: a concurrent patch removed the entry while this
	// one was setting it. Nothing was written; the caller retries.
	ErrEntryContended = errors.New("entry was removed while it was being set; retry the patch")
)

// SetEntry sets the value under a namespace and key on a node, adding the
// entry or replacing its value, and makes the actor its writer. Setting
// the value already stored changes nothing.
type SetEntry struct {
	// Node is a node reference.
	Node string `json:"node"`
	// Namespace is `<prefix>/<name>`, such as `stead.ing/votes`.
	Namespace string `json:"namespace"`
	// Key is the entry's key within the namespace.
	Key string `json:"key"`
	// Value is any JSON value but null, under [Limits.EntryValueBytes]
	// encoded.
	Value any `json:"value"`

	// encoded is Value as JSON, kept by validate for the write.
	encoded json.RawMessage
}

// RemoveEntry removes the entry under a namespace and key on a node. The
// removal is an event that records the entry as it stood.
type RemoveEntry struct {
	// Node is a node reference.
	Node string `json:"node"`
	// Namespace is the entry's namespace.
	Namespace string `json:"namespace"`
	// Key is the entry's key.
	Key string `json:"key"`
}

func (s *SetEntry) validate(l Limits) error {
	if err := validateEntryAddress(s.Namespace, s.Key); err != nil {
		return err
	}
	if s.Value == nil {
		return ErrEntryValueRequired
	}
	encoded, err := json.Marshal(s.Value)
	if err != nil {
		return fmt.Errorf("entry value: %w", err)
	}
	s.encoded = encoded
	return exceeded(LimitEntryValueBytes, int64(len(encoded)), int64(l.EntryValueBytes))
}

func (r *RemoveEntry) validate() error {
	return validateEntryAddress(r.Namespace, r.Key)
}

// dnsLabel is one label of a DNS subdomain, lowercase.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// namespaceName is the part of a namespace after its prefix.
var namespaceName = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)

// ValidateNamespace rejects a namespace that is not `<prefix>/<name>`
// after Kubernetes annotation keys, or is reserved for skift.
func ValidateNamespace(namespace string) error {
	prefix, name, ok := strings.Cut(namespace, "/")
	if !ok || prefix == "" || len(prefix) > maxNamespacePrefix || len(name) > maxNamespaceName || !namespaceName.MatchString(name) {
		return fmt.Errorf("namespace %q: %w", namespace, ErrEntryNamespace)
	}
	for label := range strings.SplitSeq(prefix, ".") {
		if len(label) > maxDNSLabel || !dnsLabel.MatchString(label) {
			return fmt.Errorf("namespace %q: %w", namespace, ErrEntryNamespace)
		}
	}
	if prefix == ReservedNamespacePrefix || strings.HasSuffix(prefix, "."+ReservedNamespacePrefix) {
		return fmt.Errorf("namespace %q: %w", namespace, ErrEntryNamespaceReserved)
	}
	return nil
}

// validateEntryAddress rejects a malformed namespace or key.
func validateEntryAddress(namespace, key string) error {
	if err := ValidateNamespace(namespace); err != nil {
		return err
	}
	if key == "" || len(key) > maxEntryKeyBytes || !utf8.ValidString(key) || strings.ContainsFunc(key, unicode.IsControl) {
		return fmt.Errorf("key %q: %w", key, ErrEntryKey)
	}
	return nil
}

func (a *applier) setEntry(ctx context.Context, op *SetEntry) error {
	node, err := a.resolver.Resolve(ctx, op.Node)
	if err != nil {
		return err
	}
	if err := a.checkEntry(ctx, node.ProjectID, op); err != nil {
		return err
	}
	at := store.GetEntryForUpdateParams{OrgID: a.orgID, NodeID: node.ID, Namespace: op.Namespace, Key: op.Key}
	added, err := a.tx.InsertEntry(ctx, store.InsertEntryParams{
		OrgID: a.orgID, NodeID: node.ID, Namespace: op.Namespace, Key: op.Key,
		Value: op.encoded, WrittenBy: a.actor.PrincipalID,
	})
	switch {
	case err == nil:
		return a.event(ctx, OpSetEntry, node.ID, node.ProjectID, nil, nil, added)
	case !errors.Is(err, store.ErrNoRows):
		return fmt.Errorf("set entry: %w", err)
	}
	// The key holds an entry, perhaps one a concurrent patch has just
	// added: lock it, and replace it unless it already holds the value.
	prior, err := a.tx.GetEntryForUpdate(ctx, at)
	if errors.Is(err, store.ErrNoRows) {
		return fmt.Errorf("entry %s %q on node %s: %w", op.Namespace, op.Key, op.Node, ErrEntryContended)
	}
	if err != nil {
		return fmt.Errorf("read entry: %w", err)
	}
	replaced, err := a.tx.ReplaceEntry(ctx, store.ReplaceEntryParams{
		OrgID: a.orgID, NodeID: node.ID, Namespace: op.Namespace, Key: op.Key,
		Value: op.encoded, WrittenBy: a.actor.PrincipalID,
	})
	if errors.Is(err, store.ErrNoRows) {
		// The value is the one stored: nothing changes and nothing is
		// recorded, whoever sent it.
		return nil
	}
	if err != nil {
		return fmt.Errorf("set entry: %w", err)
	}
	return a.event(ctx, OpSetEntry, node.ID, node.ProjectID, nil, prior, replaced)
}

func (a *applier) removeEntry(ctx context.Context, op *RemoveEntry) error {
	node, err := a.resolver.Resolve(ctx, op.Node)
	if err != nil {
		return err
	}
	removed, err := a.tx.DeleteEntry(ctx, store.DeleteEntryParams{
		OrgID: a.orgID, NodeID: node.ID, Namespace: op.Namespace, Key: op.Key,
	})
	if errors.Is(err, store.ErrNoRows) {
		return fmt.Errorf("entry %s %q on node %s: %w", op.Namespace, op.Key, op.Node, ErrEntryNotFound)
	}
	if err != nil {
		return fmt.Errorf("remove entry: %w", err)
	}
	return a.event(ctx, OpRemoveEntry, node.ID, node.ProjectID, nil, removed, nil)
}

// EntryPage is one page of a node's entries, in namespace then key order,
// and the position the next page starts after. Next is nil on the last
// page.
type EntryPage struct {
	Entries []Entry      `json:"entries"`
	Next    *EntryCursor `json:"next,omitempty"`
}

// EntryCursor is where a page of entries ended: the namespace and key of
// its last entry.
type EntryCursor struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
}

// ListEntries returns a page of the entries on the node ref names, of one
// namespace when namespace is not empty, after the cursor when one is
// given. project is what a bare `#7` resolves in, and may be empty when
// ref carries its own.
func (g *Service) ListEntries(ctx context.Context, orgID, project, ref, namespace string, after *EntryCursor, pageSize int) (*EntryPage, error) {
	var out *EntryPage
	err := g.s.WithTx(ctx, func(ctx context.Context, tx store.Tx) error {
		resolved, err := resolveNode(ctx, tx, orgID, project, ref)
		if err != nil {
			return err
		}
		out, err = ListEntries(ctx, tx, orgID, resolved.ID, namespace, after, pageSize)
		return err
	})
	return out, err
}

// ListEntries returns a page of a node's entries, of one namespace when
// namespace is not empty, after the cursor when one is given. pageSize is
// bounded by [Limits.PageSize].
func ListEntries(ctx context.Context, tx store.Tx, orgID, nodeID, namespace string, after *EntryCursor, pageSize int) (*EntryPage, error) {
	if namespace != "" {
		if err := ValidateNamespace(namespace); err != nil {
			return nil, err
		}
	}
	size, err := boundPageSize(pageSize, ActiveLimits())
	if err != nil {
		return nil, err
	}
	if err := nodeExists(ctx, tx, orgID, nodeID); err != nil {
		return nil, err
	}
	// A first page of one namespace starts at it rather than scanning the
	// node's earlier namespaces: no key is empty, so after (namespace, "")
	// is the namespace's first entry.
	params := store.ListEntriesParams{OrgID: orgID, NodeID: nodeID, Namespace: optional(namespace), AfterNamespace: namespace, PageSize: int32(size + 1)}
	if after != nil {
		params.AfterNamespace, params.AfterKey = after.Namespace, after.Key
	}
	rows, err := tx.ListEntries(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("read entries of node %s: %w", nodeID, err)
	}
	page := &EntryPage{Entries: rows}
	if len(rows) > size {
		page.Entries = rows[:size]
		last := page.Entries[size-1]
		page.Next = &EntryCursor{Namespace: last.Namespace, Key: last.Key}
	}
	return page, nil
}

// EntryCount is how many entries a node holds in one namespace.
type EntryCount struct {
	Namespace string `json:"namespace"`
	Entries   int64  `json:"entries"`
}

// CountEntries returns, for each of the nodes holding any, how many
// entries it holds per namespace, in namespace order. Derived on every
// read; nothing stores a count.
func CountEntries(ctx context.Context, tx store.Tx, orgID string, nodeIDs []string) (map[string][]EntryCount, error) {
	counts := map[string][]EntryCount{}
	if len(nodeIDs) == 0 {
		return counts, nil
	}
	rows, err := tx.CountEntries(ctx, store.CountEntriesParams{OrgID: orgID, NodeIds: nodeIDs})
	if err != nil {
		return nil, fmt.Errorf("count entries: %w", err)
	}
	for _, r := range rows {
		counts[r.NodeID] = append(counts[r.NodeID], EntryCount{Namespace: r.Namespace, Entries: r.Entries})
	}
	return counts, nil
}
