// Command modelchange refuses a change that removes or rewords a line of the
// data model's contract until the change explains it. hk runs it as the
// model-change step, from the repository root:
//
//	go run ./internal/tools/modelchange
//
// The contract is the proto, the domain model and core principles, the ADRs,
// the authorization policy, and the migrations and queries (see surface in
// check.go). The check compares the working tree, uncommitted edits
// included, with the merge base of HEAD and origin/main. It splits every
// contract file into units: a line of code, a sentence of a run of comment
// lines (a wrapped sentence is one unit), and in Markdown a sentence or table
// cell. A unit is removed or reworded when its exact text occurs fewer times
// across the whole contract than at the merge base and it sat on a line the
// diff removed, so extending a line, which changes it, counts, and so does
// commenting out a line of code.
// Each must be quoted in a model-changes/<slug>.md file that the change
// adds or modifies, with prose after the quote saying why. Moving,
// re-indenting, re-wrapping and adding text is not a change.
//
// It exits 0 when nothing is left unexplained, and 1 when something is, or
// when the merge base cannot be found in a repository that has a remote. A
// repository with no commit or no remote, such as a copy of the tree, has
// nothing to compare with, and passes, saying so.
package main

import "os"

func main() {
	os.Exit(run(config{root: ".", base: "origin/main"}, os.Stdout))
}
