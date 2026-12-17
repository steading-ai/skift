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

func sliceEntries(rows []escape) []TableEntry {
	entries := make([]TableEntry, len(rows))
	for i, r := range rows {
		entries[i] = Entry(r.name, r)
	}
	return entries
}
