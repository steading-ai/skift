package main

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The sweep makes one kind of edit to every eligible line of the real
// contract at once, so no one has to imagine the edit. Two lists of
// operators: edits the check must report, and edits it must not. What
// counts as an eligible line is worked out here, not by the check's parser,
// so a parser that drops lines is caught.

// eligible reports whether a line holds anything to lose: it is not blank
// and has a letter or a digit.
func eligible(line string) bool {
	return strings.IndexFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// lineEdit changes one line. keep false deletes it.
type lineEdit func(line string) (edited string, keep bool)

// stop is the full stop that ends a line's last sentence; inner is one that
// ends a sentence earlier in it.
var (
	stop      = regexp.MustCompile(`[.!?]["')\]]*$`)
	inner     = regexp.MustCompile(`[.!?]["')\]]*\s+`)
	firstWord = regexp.MustCompile(`[A-Za-z0-9_]+`)
	// prefix is what starts a line without being its words: a comment
	// marker, a quote, a heading's hashes, a list marker.
	prefix = regexp.MustCompile(`^\s*(?:(?://+|--+|#+)\s*)?(?:>\s*)*(?:(?:[-*+]|[0-9]+[.)])\s+)?`)
)

// eachUnit makes edit to every sentence of a line, and in a table row of
// every cell, so that no sentence survives to stand in for another that was
// edited. A sentence with no letter or digit is left alone.
func eachUnit(l string, edit func(sentence string) string) string {
	t := strings.TrimRight(l, " \t")
	if strings.HasPrefix(strings.TrimSpace(t), "|") && strings.HasSuffix(t, "|") {
		cells := strings.Split(strings.TrimSuffix(t, "|"), "|")
		for i := 1; i < len(cells); i++ {
			if strings.TrimSpace(cells[i]) != "" {
				cells[i] = " " + eachSentence(strings.TrimSpace(cells[i]), edit) + " "
			}
		}
		return strings.Join(cells, "|") + "|"
	}
	m := prefix.FindString(t)
	return m + eachSentence(t[len(m):], edit)
}

func eachSentence(t string, edit func(string) string) string {
	var b strings.Builder
	piece := func(seg string) {
		core := strings.TrimRight(seg, " ")
		if eligible(core) {
			b.WriteString(edit(core))
		} else {
			b.WriteString(core)
		}
		b.WriteString(seg[len(core):])
	}
	from := 0
	for _, loc := range inner.FindAllStringIndex(t, -1) {
		piece(t[from:loc[1]])
		from = loc[1]
	}
	piece(t[from:])
	return b.String()
}

// The word goes before the full stop that ends the sentence: after it, it
// would be a new sentence, and adding a sentence is no change.
func appendWord(s string) string {
	if loc := stop.FindStringIndex(s); loc != nil {
		return s[:loc[0]] + " zzq" + s[loc[0]:]
	}
	return s + " zzq"
}

func changeWord(s string) string {
	loc := firstWord.FindStringIndex(s)
	old := s[loc[0]:loc[1]]
	repl := "zzq"
	if old == repl {
		repl = "yyq"
	}
	return s[:loc[0]] + repl + s[loc[1]:]
}

func insertNot(s string) string {
	start := strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
	var gaps []int // spaces between two non-space characters, after the first letter
	for i := start; i+1 < len(s); i++ {
		if s[i] == ' ' && s[i-1] != ' ' && s[i+1] != ' ' {
			gaps = append(gaps, i)
		}
	}
	if len(gaps) == 0 {
		return s[:start] + "NOT " + s[start:]
	}
	at := gaps[len(gaps)/2]
	return s[:at] + " NOT" + s[at:]
}

var mustReport = []struct {
	name string
	edit lineEdit
}{
	{"append a word", func(l string) (string, bool) { return eachUnit(l, appendWord), true }},
	{"delete the line", func(string) (string, bool) { return "", false }},
	{"change one word or number", func(l string) (string, bool) { return eachUnit(l, changeWord), true }},
	{"insert NOT mid-line", func(l string) (string, bool) { return eachUnit(l, insertNot), true }},
}

// editLines applies edit to every eligible line of content.
func editLines(content string, edit lineEdit) string {
	var out []string
	for _, l := range strings.Split(content, "\n") {
		if !eligible(l) {
			out = append(out, l)
		} else if n, keep := edit(l); keep {
			out = append(out, n)
		}
	}
	return strings.Join(out, "\n")
}

// editLine applies edit to the line at index i only.
func editLine(content string, i int, edit lineEdit) string {
	lines := strings.Split(content, "\n")
	if n, keep := edit(lines[i]); keep {
		lines[i] = n
	} else {
		lines = append(lines[:i], lines[i+1:]...)
	}
	return strings.Join(lines, "\n")
}

// contract is the files of this tree the check treats as the data model's
// contract, found with the check's own patterns.
type contract map[string]string

func (c contract) paths() []string {
	ps := make([]string, 0, len(c))
	for p := range c {
		ps = append(ps, p)
	}
	sort.Strings(ps)
	return ps
}

func repoRoot() string {
	dir, err := os.Getwd()
	Expect(err).NotTo(HaveOccurred())
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		Expect(parent).NotTo(Equal(dir), "no go.mod above the spec")
		dir = parent
	}
}

func loadContract() contract {
	root := repoRoot()
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	Expect(err).NotTo(HaveOccurred())
	c := contract{}
	for _, p := range names(string(out)) {
		if !inSurface(p) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if os.IsNotExist(err) {
			continue
		}
		Expect(err).NotTo(HaveOccurred())
		c[p] = string(b)
	}
	// A pattern that matches nothing would sweep nothing, and pass.
	for i, re := range surfaceRes {
		n := 0
		for p := range c {
			if re.MatchString(p) {
				n++
			}
		}
		Expect(n).To(BeNumerically(">", 0), "surface pattern %q matches no file of this tree", surface[i])
	}
	return c
}

// job is a set of edits to make on top of the base, then check.
type job struct {
	name  string
	edits map[string]string
	// file and line, when the job edits one line: where it must be reported.
	file string
	line int
}

type outcome struct {
	job  job
	code int
	out  string
	err  error
}

// pool is sandboxes holding the contract as origin/main, so jobs can run in
// parallel, each in a sandbox of its own.
type pool chan sandbox

func newPool(c contract, size int) pool {
	p := make(pool, size)
	for i := 0; i < size; i++ {
		p <- sandbox{GinkgoT().TempDir()}.mustNew(c)
	}
	return p
}

// runAll runs every job, size at a time, and returns the outcomes in order.
func (p pool) runAll(jobs []job) []outcome {
	results := make([]outcome, len(jobs))
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := <-p
			defer func() { p <- s }()
			code, out, err := s.try(jobs[i].edits)
			results[i] = outcome{jobs[i], code, out, err}
		}()
	}
	wg.Wait()
	return results
}

// missed lists the eligible lines of the base that no reported range holds,
// except the lines in excluded.
func missed(base contract, out string, files []string) []string {
	got := reported(out)
	var lost []string
	for _, f := range files {
		for i, l := range strings.Split(base[f], "\n") {
			if eligible(l) && !covered(got[f], i+1) && !excluded(f, i+1, l) {
				lost = append(lost, fmt.Sprintf("%s:%d: %s", f, i+1, strings.TrimSpace(l)))
			}
		}
	}
	return lost
}

// excluded lists the lines of the real contract that a "must report" edit
// legitimately cannot make the check report. None today. A line goes here
// only with the reason, and only after the check was shown unable to report
// it; loosening the assertion is never the way.
func excluded(file string, line int, text string) bool { return false }

func show(list []string) string {
	if len(list) > 12 {
		list = append(list[:12:12], fmt.Sprintf("... and %d more", len(list)-12))
	}
	return strings.Join(list, "\n")
}

// edit makes the edits of an operator over every file.
func (c contract) edit(f func(path, content string) string) map[string]string {
	edits := map[string]string{}
	for p, content := range c {
		edits[p] = f(p, content)
	}
	return edits
}

// mustNot are the edits of a whole contract that the check must not report.
var mustNot = []struct {
	name   string
	change func(contract) map[string]string
}{
	{"re-indent every line", reindent},
	{"add new lines between existing ones", addLines},
	{"add new sentences to existing lines", addSentences},
	{"add a column to every table", addColumn},
	{"move each file's content to another file of its kind", moveContent},
	{"re-wrap comments at 30 columns", func(c contract) map[string]string { return rewrap(c, 30) }},
	{"re-wrap comments at 200 columns", func(c contract) map[string]string { return rewrap(c, 200) }},
}

// singleLines picks the lines edited one at a time: two of every file, each
// with a different operator, chosen by position so the sample is the same on
// every run and every operator meets many files.
func singleLines(base contract) []job {
	var jobs []job
	for i, p := range base.paths() {
		var idx []int
		for n, l := range strings.Split(base[p], "\n") {
			if eligible(l) {
				idx = append(idx, n)
			}
		}
		if len(idx) == 0 {
			continue
		}
		for k := 0; k < 2; k++ {
			op := mustReport[(i+2*k)%len(mustReport)]
			n := idx[(i*7+k*len(idx)/2+len(idx)/3)%len(idx)]
			name := fmt.Sprintf("%s line %d: %s", p, n+1, op.name)
			jobs = append(jobs, job{name, map[string]string{p: editLine(base[p], n, op.edit)}, p, n + 1})
		}
	}
	return jobs
}

var _ = Describe("The model change check swept over this tree's contract", Label("unit"), Ordered, ContinueOnFailure, func() {
	var (
		base    contract
		results map[string]outcome
		single  []job
	)

	// Every run goes at once, each in a sandbox of its own, so the sweep costs
	// the slowest run times a few, not the sum.
	BeforeAll(func() {
		base = loadContract()
		var jobs []job
		for _, op := range mustReport {
			jobs = append(jobs, job{name: op.name, edits: base.edit(func(_, c string) string { return editLines(c, op.edit) })})
		}
		for _, m := range mustNot {
			jobs = append(jobs, job{name: m.name, edits: m.change(base)})
		}
		jobs = append(jobs, job{name: commentOutName, edits: commentOut(base)})
		single = singleLines(base)
		jobs = append(jobs, single...)
		results = map[string]outcome{}
		for _, r := range newPool(base, min(runtime.NumCPU(), 8)).runAll(jobs) {
			Expect(r.err).NotTo(HaveOccurred(), r.job.name)
			results[r.job.name] = r
		}
	})

	// The sweep only covers what the surface names, so a pattern dropped from
	// the surface would shrink the sweep and pass it. These two say what the
	// surface must hold without asking the surface.
	Describe("the surface", func() {
		It("holds every file the contract's documents and directories hold", func() {
			root := repoRoot()
			contractDirs := map[string]string{
				"proto": ".proto", "docs/adrs": ".md", "policy": ".rego",
				"internal/store/migrations": ".sql", "internal/store/queries": ".sql",
			}
			want := []string{"docs/domain-model.md", "docs/core-principles.md"}
			for dir, ext := range contractDirs {
				found := 0
				Expect(filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
					if err == nil && !d.IsDir() && strings.HasSuffix(p, ext) && !strings.HasSuffix(p, "_test.rego") {
						rel, _ := filepath.Rel(root, p)
						want = append(want, filepath.ToSlash(rel))
						found++
					}
					return err
				})).To(Succeed())
				Expect(found).To(BeNumerically(">", 0), dir)
			}
			var outside []string
			for _, p := range want {
				if !inSurface(p) {
					outside = append(outside, p)
				}
			}
			Expect(outside).To(BeEmpty(), "contract files the surface leaves out")
			Expect(inSurface("policy/skift_test.rego")).To(BeFalse(), "the policy's specs are not the contract")
		})

		It("is what hk.pkl's model-change step watches", func() {
			b, err := os.ReadFile(filepath.Join(repoRoot(), "hk.pkl"))
			Expect(err).NotTo(HaveOccurred())
			step := regexp.MustCompile(`(?s)\["model-change"\]\s*\{\s*glob = List\(([^)]*)\)`).FindSubmatch(b)
			Expect(step).NotTo(BeNil(), "no model-change step with a glob in hk.pkl")
			var globs []string
			for _, g := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(step[1], -1) {
				if string(g[1]) != explanationDir+"/**" {
					globs = append(globs, string(g[1]))
				}
			}
			Expect(globs).To(ConsistOf(surface))
		})
	})

	Describe("an edit to every eligible line at once", func() {
		DescribeTable("is reported on every line",
			func(name string) {
				r := results[name]

				Expect(r.code).To(Equal(1), r.out)
				lost := missed(base, r.out, base.paths())
				Expect(lost).To(BeEmpty(), "lines the check did not report:\n%s", show(lost))
			},
			func() []TableEntry {
				var es []TableEntry
				for _, op := range mustReport {
					es = append(es, Entry(op.name, op.name))
				}
				return es
			}(),
		)

		DescribeTable("is not reported",
			func(name string) {
				r := results[name]

				Expect(r.code).To(Equal(0), r.out)
				Expect(r.out).To(BeEmpty())
			},
			func() []TableEntry {
				var es []TableEntry
				for _, m := range mustNot {
					es = append(es, Entry(m.name, m.name))
				}
				return es
			}(),
		)
	})

	It("reports every line of code when all of it is commented out", func() {
		r := results[commentOutName]

		Expect(r.code).To(Equal(1), r.out)
		var lost []string
		for _, l := range missed(base, r.out, base.paths()) {
			p, rest, _ := strings.Cut(l, ":")
			_, text, _ := strings.Cut(rest, ": ")
			if lineMarker[path.Ext(p)] != "" && !isComment(text) {
				lost = append(lost, l)
			}
		}
		Expect(lost).To(BeEmpty(), "lines the check did not report:\n%s", show(lost))
	})

	It("accepts its own paste block for the whole contract, once each TODO is a reason", func() {
		gone := results["delete the line"]
		_, paste, found := strings.Cut(gone.out, "then fill in:\n")
		Expect(found).To(BeTrue())
		edits := maps.Clone(gone.job.edits)
		edits["model-changes/all.md"] = regexp.MustCompile(`(?m)^TODO:.*$`).ReplaceAllString(paste, "A reason.")

		r := newPool(base, 1).runAll([]job{{name: "explained", edits: edits}})[0]

		Expect(r.err).NotTo(HaveOccurred())
		unexplained, _, _ := strings.Cut(r.out, "\nexplained:")
		Expect(r.code).To(Equal(0), show(strings.Split(unexplained, "\n")))
	})

	// Editing every line at once can hide one unit masking another; one at a
	// time cannot.
	It("reports an edit to one line alone", func() {
		Expect(single).NotTo(BeEmpty())
		var wrong []string
		for _, j := range single {
			r := results[j.name]
			if r.code != 1 || !covered(reported(r.out)[j.file], j.line) {
				wrong = append(wrong, j.name)
			}
		}
		Expect(wrong).To(BeEmpty(), "single-line edits not reported:\n%s", show(wrong))
	})
})

const commentOutName = "comment out every line of code"

// lineMarker is what starts a comment line in each kind of contract file
// that holds code.
var lineMarker = map[string]string{".proto": "//", ".sql": "--", ".rego": "#"}

func commentOut(c contract) map[string]string {
	return c.edit(func(p, s string) string {
		marker := lineMarker[path.Ext(p)]
		if marker == "" {
			return s
		}
		return editLines(s, func(l string) (string, bool) {
			if isComment(strings.TrimSpace(l)) {
				return l, true
			}
			return marker + " " + l, true
		})
	})
}

// addColumn puts a new cell at the end of every table row, and a table's
// cells are what the check compares, not its rows.
func addColumn(c contract) map[string]string {
	return c.edit(func(_, s string) string {
		lines := strings.Split(s, "\n")
		for i, l := range lines {
			if t := strings.TrimRight(l, " \t"); strings.HasPrefix(strings.TrimSpace(t), "|") && strings.HasSuffix(t, "|") {
				lines[i] = t + " Added |"
			}
		}
		return strings.Join(lines, "\n")
	})
}

func reindent(c contract) map[string]string {
	return c.edit(func(_, s string) string {
		lines := strings.Split(s, "\n")
		for i, l := range lines {
			if l != "" {
				lines[i] = "  \t" + l
			}
		}
		return strings.Join(lines, "\n")
	})
}

var commentMarker = regexp.MustCompile(`^(\s*)(//+|--+|#+)\s`)

// addLines puts a new sentence on a line of its own after each line that
// ends a sentence or a statement, which in a run of comment lines is the
// line that ends with a full stop, or the last one.
func addLines(c contract) map[string]string {
	return c.edit(func(p, s string) string {
		lines := strings.Split(s, "\n")
		var out []string
		for i, l := range lines {
			out = append(out, l)
			if !eligible(l) {
				continue
			}
			m := commentMarker.FindStringSubmatch(l)
			if m == nil || strings.HasSuffix(p, ".md") {
				out = append(out, fmt.Sprintf("Added line %d.", i+1))
				continue
			}
			mid := i+1 < len(lines) && commentMarker.MatchString(lines[i+1]) && eligible(lines[i+1]) &&
				!strings.HasSuffix(strings.TrimSpace(l), ".")
			if !mid {
				out = append(out, m[1]+m[2]+fmt.Sprintf(" Added line %d.", i+1))
			}
		}
		return strings.Join(out, "\n")
	})
}

var sentenceEnd = regexp.MustCompile(`(^|\s)([A-Za-z]{2,})\. `)

// addSentences adds a sentence to the end of each prose line that ends
// with a full stop, and inside each Markdown line after its first sentence.
func addSentences(c contract) map[string]string {
	return c.edit(func(p, s string) string {
		lines := strings.Split(s, "\n")
		md := strings.HasSuffix(p, ".md")
		for i, l := range lines {
			t := strings.TrimRight(l, " ")
			if !eligible(t) || !strings.HasSuffix(t, ".") || strings.HasPrefix(strings.TrimSpace(t), "|") {
				continue
			}
			if md {
				if loc := sentenceEnd.FindStringSubmatchIndex(t); loc != nil {
					at := loc[5] + 1 // after the full stop
					t = t[:at] + " Added in the middle." + t[at:]
				}
			}
			lines[i] = t + " Added at the end."
		}
		return strings.Join(lines, "\n")
	})
}

// moveContent hands each file's content to the next file of its kind (its
// extension), the last one's to the first, so every line leaves its file
// and stays in the contract. A kind of one file stays as it is.
func moveContent(c contract) map[string]string {
	kinds := map[string][]string{}
	for _, p := range c.paths() {
		kinds[path.Ext(p)] = append(kinds[path.Ext(p)], p)
	}
	edits := map[string]string{}
	for _, ps := range kinds {
		for i, p := range ps {
			edits[p] = c[ps[(i+1)%len(ps)]]
		}
	}
	return edits
}

// rewrap joins each run of whole-line comments in code files and wraps it
// again at width columns.
func rewrap(c contract, width int) map[string]string {
	return c.edit(func(p, s string) string {
		if strings.HasSuffix(p, ".md") {
			return s
		}
		lines := strings.Split(s, "\n")
		var out []string
		for i := 0; i < len(lines); {
			m := commentMarker.FindStringSubmatch(lines[i])
			if m == nil || !eligible(lines[i]) {
				out = append(out, lines[i])
				i++
				continue
			}
			var words []string
			for i < len(lines) && commentMarker.MatchString(lines[i]) && eligible(lines[i]) {
				words = append(words, strings.Fields(commentMarker.ReplaceAllString(lines[i], ""))...)
				i++
			}
			prefix := m[1] + m[2] + " "
			cur := prefix
			for _, w := range words {
				if len(cur) > len(prefix) && len(cur)+1+len(w) > width {
					out = append(out, cur)
					cur = prefix
				}
				if len(cur) > len(prefix) {
					cur += " "
				}
				cur += w
			}
			out = append(out, cur)
		}
		return strings.Join(out, "\n")
	})
}
