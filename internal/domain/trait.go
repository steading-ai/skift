package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/steading-ai/skift/internal/store"
)

// A trait is a project's declaration of what a namespace of entries means
// and, optionally, the shape its entries must take. See the Traits section
// of docs/domain-model.md and docs/adrs/019-entries-and-traits.md.

// maxTraitSummaryBytes bounds a trait's summary: one line, which the MCP
// server's instructions carry for every trait of a session's project.
const maxTraitSummaryBytes = 200

// ErrTraitInvalid: a trait declaration the service refuses. The error
// wrapping it names the trait and what is wrong.
var ErrTraitInvalid = errors.New("trait is invalid")

// Trait is a project's declaration of one namespace of entries.
type Trait struct {
	// Namespace is the namespace it describes, unique within the project.
	Namespace string `json:"namespace"`
	// Summary is one line: what the namespace is for and when to use it.
	Summary string `json:"summary"`
	// Guide is Markdown: how to use the namespace. Optional.
	Guide string `json:"guide,omitempty"`
	// Schema is a JSON Schema every entry of the namespace must match, as
	// the document {"key": <key>, "value": <value>}. Optional.
	Schema json.RawMessage `json:"schema,omitempty"`
}

// EntrySchemaError: an entry its namespace's trait refuses.
type EntrySchemaError struct {
	// Namespace is the namespace, and so the trait, that refused it.
	Namespace string
	// Key is the entry's key.
	Key string
	// Err is what failed to match.
	Err error
}

func (e *EntrySchemaError) Error() string {
	return fmt.Sprintf("entry %q does not match trait %s: %v", e.Key, e.Namespace, e.Err)
}

func (e *EntrySchemaError) Unwrap() error { return e.Err }

// ProjectTraits decodes the traits a project declares.
func ProjectTraits(p *Project) ([]Trait, error) {
	var traits []Trait
	if len(p.Traits) == 0 {
		return traits, nil
	}
	if err := json.Unmarshal(p.Traits, &traits); err != nil {
		return nil, fmt.Errorf("project %s traits: %w", p.Slug, err)
	}
	return traits, nil
}

// encodeTraits validates a project's declaration and encodes it for the
// row: every namespace valid and declared once, every summary one line,
// guides and schemas under their ceilings, and every schema compiled.
func encodeTraits(l Limits, traits []Trait) (json.RawMessage, error) {
	if err := exceeded(LimitTraitsPerProject, int64(len(traits)), int64(l.TraitsPerProject)); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, t := range traits {
		if err := ValidateNamespace(t.Namespace); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTraitInvalid, err)
		}
		if seen[t.Namespace] {
			return nil, fmt.Errorf("%w: %s is declared twice", ErrTraitInvalid, t.Namespace)
		}
		seen[t.Namespace] = true
		if strings.TrimSpace(t.Summary) == "" || len(t.Summary) > maxTraitSummaryBytes || strings.ContainsFunc(t.Summary, unicode.IsControl) {
			return nil, fmt.Errorf("%w: %s needs a summary of one line, at most %d bytes", ErrTraitInvalid, t.Namespace, maxTraitSummaryBytes)
		}
		if err := exceeded(LimitTraitGuideBytes, int64(len(t.Guide)), int64(l.TraitGuideBytes)); err != nil {
			return nil, err
		}
		if len(t.Schema) == 0 {
			continue
		}
		if err := exceeded(LimitTraitSchemaBytes, int64(len(t.Schema)), int64(l.TraitSchemaBytes)); err != nil {
			return nil, err
		}
		if _, err := compileSchema(t.Schema); err != nil {
			return nil, fmt.Errorf("%w: %s schema: %w", ErrTraitInvalid, t.Namespace, err)
		}
	}
	if traits == nil {
		traits = []Trait{}
	}
	return json.Marshal(traits)
}

// compileSchema resolves a schema for validation. A schema is whole as it
// is declared, so one that refers outside itself does not compile.
func compileSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}

// checkEntry refuses an entry its namespace's trait does not admit, on
// the project the node belongs to. A namespace with no trait, or a trait
// with no schema, admits any value.
func (a *applier) checkEntry(ctx context.Context, projectID string, op *SetEntry) error {
	schema, err := a.entrySchema(ctx, projectID, op.Namespace)
	if err != nil || schema == nil {
		return err
	}
	var value any
	if err := json.Unmarshal(op.encoded, &value); err != nil {
		return fmt.Errorf("entry value: %w", err)
	}
	if err := schema.Validate(map[string]any{"key": op.Key, "value": value}); err != nil {
		return &EntrySchemaError{Namespace: op.Namespace, Key: op.Key, Err: err}
	}
	return nil
}

// entrySchema is the compiled schema of the project's trait for the
// namespace, or nil when it declares none, compiled once per patch.
func (a *applier) entrySchema(ctx context.Context, projectID, namespace string) (*jsonschema.Resolved, error) {
	at := projectID + "\x00" + namespace
	if schema, ok := a.schemas[at]; ok {
		return schema, nil
	}
	project := a.project
	if project == nil || project.ID != projectID {
		p, err := a.tx.GetProject(ctx, store.GetProjectParams{OrgID: a.orgID, ID: projectID})
		if err != nil {
			return nil, fmt.Errorf("read project %s: %w", projectID, err)
		}
		project = &p
	}
	traits, err := ProjectTraits(project)
	if err != nil {
		return nil, err
	}
	var schema *jsonschema.Resolved
	for _, t := range traits {
		if t.Namespace == namespace && len(t.Schema) > 0 {
			if schema, err = compileSchema(t.Schema); err != nil {
				return nil, fmt.Errorf("trait %s schema: %w", namespace, err)
			}
		}
	}
	if a.schemas == nil {
		a.schemas = map[string]*jsonschema.Resolved{}
	}
	a.schemas[at] = schema
	return schema, nil
}
