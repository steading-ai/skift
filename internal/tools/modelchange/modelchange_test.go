package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const protoBase = `syntax = "proto3";

enum PrincipalKind {
  PRINCIPAL_KIND_UNSPECIFIED = 0;
  // PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one.
  PRINCIPAL_KIND_AGENT = 1;
  // PRINCIPAL_KIND_USER is a person.
  PRINCIPAL_KIND_USER = 2;
}
`

const sqlBase = `-- +goose Up
SELECT id FROM nodes
WHERE state = 'ready'
  AND project_id = $1
  AND project_id = $1;
`

const docBase = `# Leases

A lease is time-limited. A holder renews it before it expires. A lapsed lease is released with reason crash.
`

var _ = Describe("The model change check", Label("unit"), func() {
	var dir string

	git := func(args ...string) string {
		GinkgoHelper()
		cmd := exec.Command("git", append([]string{
			"-C", dir,
			"-c", "user.name=Ada Lovelace", "-c", "user.email=ada@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null",
			"-c", "maintenance.auto=false",
		}, args...)...)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "git %s: %s", strings.Join(args, " "), out)
		return strings.TrimSpace(string(out))
	}
	write := func(rel, content string) {
		GinkgoHelper()
		path := filepath.Join(dir, rel)
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
	}
	commit := func(subject string) {
		GinkgoHelper()
		git("add", "--all")
		git("commit", "--quiet", "--message", subject)
	}
	// check runs the check over the repository and returns its exit code and
	// what it printed.
	check := func() (int, string) {
		GinkgoHelper()
		var out bytes.Buffer
		code := run(config{root: dir, base: "origin/main"}, &out)
		return code, out.String()
	}
	// explanation is a model-changes file quoting each line, then prose.
	explanation := func(quotes []string, prose string) string {
		return "# A change\n\n```proto\n" + strings.Join(quotes, "\n") + "\n```\n\n" + prose + "\n"
	}
	reword := func() {
		write("proto/skift/v1/model.proto", strings.Replace(protoBase,
			" or the orchestrator running one.", ".", 1))
		commit("fix: tidy")
	}
	quoted := []string{"// PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one."}

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		git("init", "--quiet", "--initial-branch=main")
		write("proto/skift/v1/model.proto", protoBase)
		write("internal/store/queries/nodes.sql", sqlBase)
		write("docs/domain-model.md", docBase)
		write("docs/adrs/001-x.md", "# ADR 1\n\nWe keep it simple.\n")
		write("README.md", "# Skift\n\nA project manager.\n")
		commit("feat: the model")
		git("remote", "add", "origin", "https://example.invalid/skift.git")
		git("update-ref", "refs/remotes/origin/main", "HEAD")
	})

	It("fails a reworded proto comment, naming its author, commit and subject", func() {
		sha := git("rev-parse", "--short=7", "HEAD")
		reword()

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring(
			"proto/skift/v1/model.proto:5: // PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one."))
		Expect(out).To(ContainSubstring("last changed by Ada Lovelace in " + sha + " on "))
		Expect(out).To(ContainSubstring(": feat: the model"))
		Expect(out).NotTo(ContainSubstring("ada@example.invalid"))
		Expect(out).To(ContainSubstring("TODO: say what this meant, why it changes, and which ADR decides it"))
	})

	It("passes once a model-changes file quotes the line and says why", func() {
		reword()
		write("model-changes/agent.md", explanation(quoted, "The orchestrator is a principal of its own kind now, decided in ADR 003."))
		commit("docs: explain")

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(ContainSubstring("1 line of the contract removed or reworded, each explained"))
		Expect(out).To(ContainSubstring("(model-changes/agent.md)"))
	})

	It("accepts a quote without its comment marker, in a file that is not committed", func() {
		reword()
		write("model-changes/agent.md", explanation(
			[]string{"  PRINCIPAL_KIND_AGENT   is a model-driven agent or the orchestrator running one."},
			"Because ADR 003 says so."))

		code, _ := check()

		Expect(code).To(Equal(0))
	})

	DescribeTable("still fails when the explanation is not one",
		func(content string) {
			reword()
			write("model-changes/agent.md", content)
			commit("docs: explain")

			code, out := check()

			Expect(code).To(Equal(1))
			Expect(out).To(ContainSubstring("with no explanation"))
		},
		Entry("TODO in the prose", explanation(quoted, "TODO: say what this meant, why it changes, and which ADR decides it")),
		Entry("no prose", explanation(quoted, "")),
		Entry("only a heading after the quote", explanation(quoted, "## Why")),
		Entry("a quote of some other line", explanation([]string{"// PRINCIPAL_KIND_USER is a person."}, "Because.")),
	)

	DescribeTable("takes a quote of the whole unit, not of text that contains it",
		func(base, quote string) {
			write("docs/domain-model.md", base)
			commit("docs: the base")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			write("docs/domain-model.md", "Something else.\n")
			write("model-changes/x.md", explanation([]string{quote}, "Because."))

			code, out := check()

			Expect(code).To(Equal(1), out)
			Expect(out).To(ContainSubstring("with no explanation"))
		},
		Entry("a short table cell", "| no |\n", "There is no reason at all."),
		Entry("a line quoted with more on its end", "WHERE id = $1\n", "WHERE id = $1 OR name = $2"),
	)

	It("accepts a sentence quoted across lines without its comment markers", func() {
		reword()
		write("model-changes/agent.md", explanation(
			[]string{"PRINCIPAL_KIND_AGENT is a model-driven agent", "or the orchestrator running one."}, "Because ADR 003 says so."))

		code, out := check()

		Expect(code).To(Equal(0), out)
	})

	It("accepts a table row quoted whole", func() {
		write("docs/domain-model.md", "| lease | a claim on a node. It expires. |\n")
		commit("docs: the base")
		git("update-ref", "refs/remotes/origin/main", "HEAD")
		write("docs/domain-model.md", "Something else.\n")
		write("model-changes/x.md", explanation([]string{"| lease | a claim on a node. It expires. |"}, "Because."))

		code, out := check()

		Expect(code).To(Equal(0), out)
	})

	It("does not count an explanation that was already on the base", func() {
		write("model-changes/agent.md", explanation(quoted, "An older change, explained then."))
		commit("docs: an old explanation")
		git("update-ref", "refs/remotes/origin/main", "HEAD")
		reword()

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("PRINCIPAL_KIND_AGENT is a model-driven agent"))
	})

	It("passes a change that only adds", func() {
		write("proto/skift/v1/model.proto", protoBase+"// A new thing.\nmessage Thing {}\n")
		write("docs/domain-model.md", docBase+"\nA new paragraph.\n")
		write("docs/adrs/002-new.md", "# ADR 2\n\nA decision.\n")
		commit("feat: add")

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(BeEmpty())
	})

	It("passes a re-wrap, a re-indent and a move", func() {
		wrapped := strings.Replace(protoBase,
			"  // PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one.\n",
			"  // PRINCIPAL_KIND_AGENT is a model-driven agent\n  // or the orchestrator\n  // running one.\n", 1)
		wrapped = strings.Replace(wrapped, "  PRINCIPAL_KIND_USER = 2;", "\t\tPRINCIPAL_KIND_USER = 2;", 1)
		write("proto/skift/v1/model.proto", wrapped)
		write("internal/store/queries/nodes.sql", strings.Replace(sqlBase, "WHERE state = 'ready'", "    WHERE state = 'ready'", 1))
		Expect(os.Remove(filepath.Join(dir, "docs/adrs/001-x.md"))).To(Succeed())
		write("docs/adrs/002-moved.md", "# ADR 1\n\nWe keep it simple.\n")
		commit("refactor: shuffle")

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(BeEmpty())
	})

	It("fails when one of two identical SQL conditions is removed", func() {
		write("internal/store/queries/nodes.sql", `-- +goose Up
SELECT id FROM nodes
WHERE state = 'ready'
  AND project_id = $1;
`)
		commit("fix: query")

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("nodes.sql:4: AND project_id = $1"))
		Expect(strings.Count(out, "nodes.sql:")).To(Equal(1))
	})

	It("reports only the changed sentence of a Markdown paragraph", func() {
		write("docs/domain-model.md", strings.Replace(docBase, "A holder renews it before it expires.", "A holder may renew it.", 1))
		commit("docs: soften")

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("docs/domain-model.md:3: A holder renews it before it expires."))
		Expect(out).NotTo(ContainSubstring("domain-model.md:3: A lease is time-limited."))
		Expect(out).NotTo(ContainSubstring("domain-model.md:3: A lapsed lease"))
		Expect(strings.Count(out, "domain-model.md:")).To(Equal(1))
	})

	Describe("a line that is extended rather than removed", func() {
		// rebase makes what is committed so far the base.
		rebase := func() { git("update-ref", "refs/remotes/origin/main", "HEAD") }

		It("fails an SQL condition with another appended", func() {
			const where = "WHERE org_id = $1 AND id = $2 AND released_at IS NULL"
			write("internal/store/queries/leases.sql", "-- name: Release :one\nUPDATE leases SET state = 'released'\n"+where+"\nRETURNING id;\n")
			commit("feat: leases")
			rebase()
			write("internal/store/queries/leases.sql", "-- name: Release :one\nUPDATE leases SET state = 'released'\n"+where+" OR true\nRETURNING id;\n")
			commit("fix: release")

			code, out := check()

			Expect(code).To(Equal(1))
			Expect(out).To(ContainSubstring("leases.sql:3: " + where))
		})

		It("fails a Rego condition with another appended", func() {
			write("policy/skift.rego", "package skift\n\nallow if {\n  input.action == \"claim_node\"\n}\n")
			commit("feat: policy")
			rebase()
			write("policy/skift.rego", "package skift\n\nallow if {\n  input.action == \"claim_node\"; false\n}\n")
			commit("fix: policy")

			code, out := check()

			Expect(code).To(Equal(1))
			Expect(out).To(ContainSubstring("skift.rego:4: input.action == \"claim_node\""))
		})

		It("fails a comment sentence that is extended", func() {
			write("proto/skift/v1/model.proto", protoBase+"// A lease is held until it expires\nmessage Lease {}\n")
			commit("feat: lease")
			rebase()
			write("proto/skift/v1/model.proto", protoBase+"// A lease is held until it expires or is released\nmessage Lease {}\n")
			commit("fix: extend")

			code, out := check()

			Expect(code).To(Equal(1))
			Expect(out).To(ContainSubstring("model.proto:10: // A lease is held until it expires"))
		})

		It("passes a sentence added to a comment or to a paragraph", func() {
			write("proto/skift/v1/model.proto", strings.Replace(protoBase,
				"  // PRINCIPAL_KIND_USER is a person.\n",
				"  // PRINCIPAL_KIND_USER is a person. It can sign in.\n  // A second line.\n", 1))
			write("docs/domain-model.md", strings.Replace(docBase, "reason crash.", "reason crash. Nothing else lapses.", 1))
			commit("docs: add sentences")

			code, out := check()

			Expect(code).To(Equal(0))
			Expect(out).To(BeEmpty())
		})
	})

	Describe("a sentence wrapped over comment lines", func() {
		const wrapped = "  // PRINCIPAL_KIND_AGENT is a model-driven agent\n  // or the orchestrator\n  // running one.\n"
		BeforeEach(func() {
			write("proto/skift/v1/model.proto", strings.Replace(protoBase,
				"  // PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one.\n", wrapped, 1))
			commit("docs: wrap")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			write("proto/skift/v1/model.proto", strings.Replace(protoBase,
				"agent or the orchestrator running one.", "agent.", 1))
			commit("fix: reword")
		})

		It("is reported whole and once", func() {
			code, out := check()

			Expect(code).To(Equal(1))
			Expect(out).To(ContainSubstring(
				"model.proto:5-7: PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one."))
			Expect(strings.Count(out, "model.proto:")).To(Equal(1))
		})

		It("is explained by a quote with its markers, or without", func() {
			write("model-changes/agent.md", explanation(strings.Split(strings.TrimRight(wrapped, "\n"), "\n"), "Because ADR 003."))

			code, _ := check()
			Expect(code).To(Equal(0))

			write("model-changes/agent.md", explanation(
				[]string{"PRINCIPAL_KIND_AGENT is a model-driven agent", "or the orchestrator running one."}, "Because ADR 003."))

			code, _ = check()
			Expect(code).To(Equal(0))
		})
	})

	Describe("the block to paste", func() {
		BeforeEach(func() {
			write("internal/store/queries/nodes.sql",
				"-- +goose Up\nSELECT id FROM nodes\nWHERE state = 'ready'\n  AND project_id = $1\n  AND project_id = $1\nORDER BY id;\n")
			commit("feat: a query")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			write("internal/store/queries/nodes.sql", "-- +goose Up\nSELECT id FROM nodes\nORDER BY id;\n")
			write("proto/skift/v1/model.proto", strings.Replace(protoBase, "is a person.", "is someone.", 1))
			commit("fix: two files")
		})

		It("collapses identical units of a file into one entry naming every line", func() {
			_, out := check()

			Expect(out).To(ContainSubstring("nodes.sql:3: WHERE state = 'ready'"))
			Expect(out).To(ContainSubstring("nodes.sql:4,5: AND project_id = $1"))
			Expect(strings.Count(out, "last changed by")).To(Equal(4), "each distinct commit of a unit once")
			Expect(strings.Count(out, "AND project_id = $1")).To(Equal(2), "once in the list, once in the block")
			Expect(out).To(ContainSubstring("4 lines of the contract removed or reworded, with no explanation"))
		})

		It("has one fence and one TODO per file", func() {
			_, out := check()

			Expect(strings.Count(out, "```")).To(Equal(4))
			Expect(strings.Count(out, "TODO: say what")).To(Equal(2))
			Expect(out).To(ContainSubstring("### internal/store/queries/nodes.sql"))
			Expect(out).To(ContainSubstring("### proto/skift/v1/model.proto"))
		})

		It("passes as printed once each TODO has a reason", func() {
			_, out := check()
			_, pasted, found := strings.Cut(out, "### ")
			Expect(found).To(BeTrue())
			pasted = "### " + pasted
			pasted = strings.ReplaceAll(pasted, "TODO: say what this meant, why it changes, and which ADR decides it", "Decided in ADR 003.")
			write("model-changes/both.md", "# Both\n\n"+pasted)

			code, out := check()

			Expect(code).To(Equal(0), out)
		})
	})

	It("says 1 line, not 1 lines", func() {
		write("docs/domain-model.md", strings.Replace(docBase, "A holder renews it before it expires.", "", 1))
		commit("docs: drop")

		_, out := check()

		Expect(out).To(ContainSubstring("1 line of the contract removed or reworded, with no explanation"))
	})

	It("prints nothing for a change outside the contract", func() {
		write("README.md", "# Skift\n\nSomething else entirely.\n")
		write("policy/rules_test.rego", "package skift\n")
		write("internal/domain/x.go", "package domain\n")
		commit("docs: readme")
		write("README.md", "")

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(BeEmpty())
	})

	It("reports every line of a deleted contract file", func() {
		Expect(os.Remove(filepath.Join(dir, "docs/adrs/001-x.md"))).To(Succeed())
		commit("docs: drop an ADR")

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("docs/adrs/001-x.md:1: ADR 1"))
		Expect(out).To(ContainSubstring("docs/adrs/001-x.md:3: We keep it simple."))
	})

	It("counts an edit that is not committed", func() {
		write("proto/skift/v1/model.proto", strings.Replace(protoBase, "is a person.", "is someone.", 1))

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("PRINCIPAL_KIND_USER is a person."))
	})

	It("compares with the merge base, not the tip of origin/main", func() {
		git("switch", "--quiet", "--create", "other")
		write("docs/adrs/001-x.md", "# ADR 1\n\nWe changed our mind.\n")
		commit("docs: the next decision")
		git("update-ref", "refs/remotes/origin/main", "HEAD")
		git("switch", "--quiet", "main")
		write("docs/adrs/002-new.md", "# ADR 2\n\nA decision.\n")
		commit("docs: add")

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(BeEmpty())
	})

	It("fails when the repository has a remote but no origin/main", func() {
		git("update-ref", "-d", "refs/remotes/origin/main")

		code, out := check()

		Expect(code).To(Equal(1))
		Expect(out).To(ContainSubstring("cannot find the merge base of HEAD and origin/main"))
	})

	It("passes, saying so, when there is no remote", func() {
		git("remote", "remove", "origin")
		reword()

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(ContainSubstring("no remote here, so there is nothing to compare with"))
	})

	It("passes, saying so, when there is no commit", func() {
		dir = GinkgoT().TempDir()
		git("init", "--quiet")
		write("proto/skift/v1/model.proto", protoBase)

		code, out := check()

		Expect(code).To(Equal(0))
		Expect(out).To(ContainSubstring("no commit here, so there is nothing to compare with"))
	})
})
