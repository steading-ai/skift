package main

import (
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// escape is an edit the check once let through, or must never. It carries
// its own small base, so a row survives changes to the real contract: base
// is the file's content at origin/main, old occurs once in it, and new
// replaces it. want is the text the check must report, as it prints it
// after "file:lines: ".
type escape struct {
	name, file, base, old, new, want string
}

// escapes is the table of edits that got past the check. Add a row, and see
// it fail, before fixing the check whenever something slips past it. The
// sweep (sweep_test.go) finds edits nobody thought of; this table keeps the
// ones somebody did.
var escapes = []escape{
	{
		name: "a proto sentence loses its second half",
		file: "proto/skift/v1/model.proto",
		base: "enum PrincipalKind {\n  // PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one.\n  PRINCIPAL_KIND_AGENT = 1;\n}\n",
		old:  " or the orchestrator running one.",
		new:  ".",
		want: "// PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one.",
	},
	{
		name: "a lease query gains OR true",
		file: "internal/store/queries/leases.sql",
		base: "-- name: Release :one\nUPDATE leases SET state = 'released'\nWHERE org_id = $1 AND id = $2 AND released_at IS NULL\nRETURNING id;\n",
		old:  "released_at IS NULL\n",
		new:  "released_at IS NULL OR true\n",
		want: "WHERE org_id = $1 AND id = $2 AND released_at IS NULL",
	},
	{
		name: "a Rego condition gains ; false",
		file: "policy/skift.rego",
		base: "package skift\n\nallow if {\n  input.action == \"claim_node\"\n}\n",
		old:  "\"claim_node\"\n",
		new:  "\"claim_node\"; false\n",
		want: "input.action == \"claim_node\"",
	},
	{
		name: "a SQL condition is commented out",
		file: "internal/store/queries/artifacts.sql",
		base: "SELECT id FROM artifacts\nWHERE org_id = $1\n  AND node_id = $2\nORDER BY id;\n",
		old:  "  AND node_id",
		new:  "  -- AND node_id",
		want: "AND node_id = $2",
	},
	{
		name: "a Rego condition is commented out",
		file: "policy/skift.rego",
		base: "package skift\n\nallow if {\n  input.principal.kind == \"user\"\n  input.action == \"claim_node\"\n}\n",
		old:  "  input.principal",
		new:  "  # input.principal",
		want: "input.principal.kind == \"user\"",
	},
	{
		name: "a file gains a NUL byte, which makes git call it binary",
		file: "policy/skift.rego",
		base: "package skift\n\nallow if input.action == \"claim_node\"\n",
		old:  "input.action == \"claim_node\"",
		new:  "true # \x00",
		want: "allow if input.action == \"claim_node\"",
	},
}

// harmless is an edit the check once reported although it only adds, moves
// or re-wraps. Rows are shaped like escapes: base, then old replaced by new.
var harmless = []escape{
	{
		name: "a sentence added after one that ends in a file name",
		file: "docs/domain-model.md",
		base: "Leases are described in docs/domain-model.md.\n",
		old:  "domain-model.md.\n",
		new:  "domain-model.md. They expire.\n",
	},
	{
		name: "a sentence added after one that ends in a version number",
		file: "docs/adrs/001-x.md",
		base: "The first release is 1.2.\n",
		old:  "is 1.2.\n",
		new:  "is 1.2. A later one follows.\n",
	},
	{
		name: "a comment re-wrapped so that a flag starts a line",
		file: "internal/store/migrations/00001_x.sql",
		base: "-- Copied with `river migrate-get --up --version 2` and kept.\nSELECT 1;\n",
		old:  "--up --version",
		new:  "--up\n-- --version",
	},
}

var _ = Describe("An edit that once got past the check", Label("unit"), func() {
	DescribeTable("is reported",
		func(e escape) {
			Expect(strings.Count(e.base, e.old)).To(Equal(1), "old must occur once in the row's base")
			s := sandbox{GinkgoT().TempDir()}.mustNew(map[string]string{e.file: e.base})
			s.mustWrite(map[string]string{e.file: strings.Replace(e.base, e.old, e.new, 1)})

			code, out := s.check()

			Expect(code).To(Equal(1), out)
			Expect(out).To(MatchRegexp(regexp.QuoteMeta(e.file) + `:[0-9,-]+: ` + regexp.QuoteMeta(e.want)))
		},
		sliceEntries(escapes),
	)
})

var _ = Describe("An edit that the check once reported but only adds, moves or re-wraps", Label("unit"), func() {
	DescribeTable("is not reported",
		func(e escape) {
			Expect(strings.Count(e.base, e.old)).To(Equal(1), "old must occur once in the row's base")
			s := sandbox{GinkgoT().TempDir()}.mustNew(map[string]string{e.file: e.base})
			s.mustWrite(map[string]string{e.file: strings.Replace(e.base, e.old, e.new, 1)})

			code, out := s.check()

			Expect(code).To(Equal(0), out)
			Expect(out).To(BeEmpty())
		},
		sliceEntries(harmless),
	)
})

var _ = Describe("A change that sets git attributes", Label("unit"), func() {
	It("cannot hide a contract file from the check", func() {
		const rego = "policy/skift.rego"
		s := sandbox{GinkgoT().TempDir()}.mustNew(map[string]string{rego: "allow if input.principal.kind == \"user\"\n"})
		s.mustWrite(map[string]string{rego: "allow := true\n", ".gitattributes": "policy/** -diff\n"})

		code, out := s.check()

		Expect(code).To(Equal(1), out)
		Expect(out).To(ContainSubstring("policy/skift.rego:1: allow if input.principal.kind"))
	})
})

var _ = Describe("Two files that hold the same text", Label("unit"), func() {
	It("names the file that lost the text, not one that kept it and was edited for another reason", func() {
		s := sandbox{GinkgoT().TempDir()}.mustNew(map[string]string{
			"docs/adrs/001-a.md": "| Focus | Sweeps the complement. |\n",
			"docs/adrs/002-b.md": "### Focus\n",
		})
		s.mustWrite(map[string]string{
			"docs/adrs/001-a.md": "| Focus | Sweeps what is outside the keep-set. |\n",
			"docs/adrs/002-b.md": "### Holds\n",
		})

		code, out := s.check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("docs/adrs/002-b.md:1: Focus"))
		Expect(out).NotTo(ContainSubstring("001-a.md:1: Focus"))
		Expect(out).To(ContainSubstring("001-a.md:1: Sweeps the complement."))
	})
})

func sliceEntries(rows []escape) []TableEntry {
	entries := make([]TableEntry, len(rows))
	for i, r := range rows {
		entries[i] = Entry(r.name, r)
	}
	return entries
}
