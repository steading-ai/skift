package main

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("The check in a pull request's CI checkout", Label("unit"), func() {
	const (
		proto = "proto/skift/v1/model.proto"
		adr   = "docs/adrs/001-x.md"
	)
	protoBase := "enum K {\n  // AGENT is a model-driven agent or the orchestrator running one.\n  AGENT = 1;\n}\n"
	adrBase := "# ADR 1\n\nWe keep it simple. We keep it small.\n"

	// CI checks out the merge of the pull request into main, detached, with
	// main as refs/remotes/origin/main: HEAD is a merge commit whose parents
	// are main's tip and the branch's.
	It("reports the branch's reworded line, and none of what main did meanwhile", func() {
		s := sandbox{GinkgoT().TempDir()}.mustNew(map[string]string{proto: protoBase, adr: adrBase})

		s.mustGit("switch", "--quiet", "--create", "feature")
		s.mustCommit("fix: reword", map[string]string{
			proto: strings.Replace(protoBase, " or the orchestrator running one", "", 1),
		})
		s.mustGit("switch", "--quiet", "main")
		s.mustCommit("docs: main moves on", map[string]string{
			adr: "# ADR 1\n\nWe keep it simple.\n",
		})
		s.mustGit("update-ref", "refs/remotes/origin/main", "HEAD")
		s.mustGit("merge", "--quiet", "--no-ff", "--no-edit", "feature")
		s.mustGit("checkout", "--quiet", "--detach", "HEAD")
		Expect(s.mustGit("rev-parse", "--abbrev-ref", "HEAD")).To(Equal("HEAD"), "detached")
		Expect(strings.Fields(s.mustGit("rev-list", "--parents", "-n", "1", "HEAD"))).To(HaveLen(3), "a merge commit")

		code, out := s.check()

		Expect(code).To(Equal(1), out)
		Expect(out).To(ContainSubstring("model.proto:2: // AGENT is a model-driven agent or the orchestrator running one."))
		Expect(out).NotTo(ContainSubstring("001-x.md"))
		Expect(out).To(ContainSubstring("1 line of the contract removed or reworded"))
	})
})
