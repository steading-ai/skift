package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// explanationDir is where a change explains the contract lines it removes.
const explanationDir = "model-changes"

// surface is the data model's contract: the files whose lines a change may
// not remove or reword unexplained. A pattern matches a whole path; "**"
// crosses directories and "*" does not. hk.pkl's model-change step lists the
// same files in its glob.
var surface = []string{
	"proto/**/*.proto",
	"docs/domain-model.md",
	"docs/core-principles.md",
	"docs/adrs/*.md",
	"policy/*.rego",
	"internal/store/migrations/*.sql",
	"internal/store/queries/*.sql",
}

// notSurface names files a surface pattern would match that are not the
// contract: the specs of the policy.
var notSurface = []string{"policy/*_test.rego"}

// matchers holds each pattern of surface and notSurface compiled.
var (
	surfaceRes    = compileAll(surface)
	notSurfaceRes = compileAll(notSurface)
)

func compileAll(patterns []string) []*regexp.Regexp {
	res := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		var b strings.Builder
		b.WriteString("^")
		for j := 0; j < len(p); j++ {
			switch {
			case strings.HasPrefix(p[j:], "**/"):
				b.WriteString("(?:.*/)?")
				j += 2
			case p[j] == '*':
				b.WriteString("[^/]*")
			default:
				b.WriteString(regexp.QuoteMeta(string(p[j])))
			}
		}
		b.WriteString("$")
		res[i] = regexp.MustCompile(b.String())
	}
	return res
}

// inSurface reports whether the slash-separated path is part of the contract.
func inSurface(p string) bool {
	return anyMatch(surfaceRes, p) && !anyMatch(notSurfaceRes, p)
}

func anyMatch(res []*regexp.Regexp, p string) bool {
	return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return re.MatchString(p) })
}

// config is one run: the repository at root, and the ref whose merge base
// with HEAD is what the working tree is compared with.
type config struct {
	root string
	base string
}

// unit is one piece of the contract a change may have removed: a code line,
// a sentence of a run of comment lines, or in Markdown a sentence or table
// cell. It sits on lines first to last of a file.
type unit struct {
	file        string
	first, last int
	// text is what is shown; key is its normalised form, which an
	// explanation quotes.
	text, key string
	// code is false for prose, which is a comment or Markdown.
	code bool
}

// id is what units are compared by. Prose may move between a comment and a
// document, but code that becomes a comment is gone, though it reads the same.
func (u unit) id() string {
	if u.code {
		return "code\x00" + u.key
	}
	return "prose\x00" + u.key
}

// lines names where the unit sits: "5", or "5-7" for a wrapped sentence.
func (u unit) lines() string {
	if u.first == u.last {
		return strconv.Itoa(u.first)
	}
	return fmt.Sprintf("%d-%d", u.first, u.last)
}

// group is the units of one file that share a key, which print once.
type group struct {
	file, text, key string
	units           []unit
}

func (g group) String() string {
	labels := make([]string, len(g.units))
	for i, u := range g.units {
		labels[i] = u.lines()
	}
	return fmt.Sprintf("%s:%s: %s", g.file, strings.Join(labels, ","), g.text)
}

// collapse groups units by file and key, in the order each group first
// appears.
func collapse(units []unit) []group {
	var groups []group
	at := map[string]int{}
	for _, u := range units {
		id := u.file + "\x00" + u.id()
		i, ok := at[id]
		if !ok {
			i = len(groups)
			at[id] = i
			groups = append(groups, group{file: u.file, text: u.text, key: u.key})
		}
		groups[i].units = append(groups[i].units, u)
	}
	return groups
}

func lineWord(n int) string {
	if n == 1 {
		return "1 line"
	}
	return fmt.Sprintf("%d lines", n)
}

// run checks cfg.root and writes what it finds to w. It returns the exit
// code: 0 when every removed or reworded unit is explained, 1 when one is
// not or the comparison cannot be made.
func run(cfg config, w io.Writer) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	g := repo(cfg.root)

	if _, err := g.git("rev-parse", "--git-dir"); err != nil {
		say("model-change: %s is not a git repository, so there is nothing to compare the contract with: %v", cfg.root, err)
		return 1
	}
	if _, err := g.git("rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		say("model-change: no commit here, so there is nothing to compare with; skipping")
		return 0
	}
	// Not `git remote`, which also names a remote only a global setting such
	// as remote.pushDefault mentions.
	if urls, _ := g.git("config", "--local", "--get-regexp", `^remote\..+\.url$`); strings.TrimSpace(urls) == "" {
		say("model-change: no remote here, so there is nothing to compare with; skipping")
		return 0
	}
	out, err := g.git("merge-base", "HEAD", cfg.base)
	if err != nil {
		say("model-change: cannot find the merge base of HEAD and %s, so the contract cannot be compared: %v; fetch %s with enough history (in CI, fetch-depth: 0)", cfg.base, err, cfg.base)
		return 1
	}
	base := strings.TrimSpace(out)

	removed, err := removedLinesByFile(g, base)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	if len(removed) == 0 {
		return 0
	}
	baseUnits, err := unitsAtBase(g, base)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	nowCount, err := countNow(g)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	changed := changedUnits(baseUnits, nowCount, removed)
	if len(changed) == 0 {
		return 0
	}

	blocks, err := explanations(g, base)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	var unexplained, explainedUnits []unit
	by := map[string]string{}
	for _, u := range changed {
		if f := explainedBy(blocks, u); f != "" {
			explainedUnits = append(explainedUnits, u)
			by[u.file+"\x00"+u.key] = f
		} else {
			unexplained = append(unexplained, u)
		}
	}
	var explained []string
	for _, gr := range collapse(explainedUnits) {
		explained = append(explained, fmt.Sprintf("  %s (%s)", gr, by[gr.file+"\x00"+gr.key]))
	}
	if len(unexplained) == 0 {
		say("model-change: %s of the contract removed or reworded, each explained:", lineWord(len(explainedUnits)))
		for _, l := range explained {
			say("%s", l)
		}
		return 0
	}

	say("model-change: %s of the contract removed or reworded, with no explanation:", lineWord(len(unexplained)))
	groups := collapse(unexplained)
	blame := map[string]map[int]blameLine{}
	for _, gr := range groups {
		say("  %s", gr)
		if blame[gr.file] == nil {
			blame[gr.file] = blameFile(g, base, gr.file)
		}
		for _, b := range commitsOf(blame[gr.file], gr.units) {
			say("    last changed by %s in %s on %s: %s", b.author, b.sha, b.date, b.subject)
		}
	}
	if len(explained) > 0 {
		say("explained:")
		for _, l := range explained {
			say("%s", l)
		}
	}
	say("")
	say("Add a model-changes/<slug>.md that quotes each line and says why it changes. This is a block per file to paste, then fill in:")
	var files []string
	quotes := map[string][]string{}
	for _, gr := range groups {
		if _, ok := quotes[gr.file]; !ok {
			files = append(files, gr.file)
		}
		quotes[gr.file] = append(quotes[gr.file], gr.text)
	}
	for _, f := range files {
		say("")
		say("### %s", f)
		say("")
		say("```")
		for _, q := range quotes[f] {
			say("%s", q)
		}
		say("```")
		say("")
		say("TODO: say what this meant, why it changes, and which ADR decides it")
	}
	return 1
}

// changedUnits picks the units of the base that are removed or reworded. A
// key is lost as many times as it occurs fewer times in the contract than at
// the base; each loss is charged to a unit of that key on a line the diff
// removed. A file that now holds the key fewer times is charged first, so
// that a line of another file which kept it, but was edited for another
// reason, does not take the blame.
func changedUnits(baseUnits []unit, now counts, removed map[string]map[int]bool) []unit {
	baseTotal := map[string]int{}
	baseFile := map[string]int{}
	for _, u := range baseUnits {
		baseTotal[u.id()]++
		baseFile[u.file+"\x00"+u.id()]++
	}
	lost := map[string]int{}
	for k, n := range baseTotal {
		lost[k] = n - now.total[k]
	}
	fileLost := map[string]int{}
	for k, n := range baseFile {
		fileLost[k] = n - now.byFile[k]
	}
	taken := make([]bool, len(baseUnits))
	for pass := 0; pass < 2; pass++ {
		for i, u := range baseUnits {
			id := u.id()
			inFile := u.file + "\x00" + id
			if taken[i] || lost[id] <= 0 || !touches(removed[u.file], u) || (pass == 0 && fileLost[inFile] <= 0) {
				continue
			}
			taken[i] = true
			lost[id]--
			fileLost[inFile]--
		}
	}
	var changed []unit
	for i, u := range baseUnits {
		if taken[i] {
			changed = append(changed, u)
		}
	}
	return changed
}

// touches reports whether any line of u is in lines.
func touches(lines map[int]bool, u unit) bool {
	for n := u.first; n <= u.last; n++ {
		if lines[n] {
			return true
		}
	}
	return false
}

// gitRepo runs git in a repository.
type gitRepo string

func repo(root string) gitRepo { return gitRepo(root) }

// git runs git with args and returns its standard output. The error carries
// what git printed to standard error.
func (r gitRepo) git(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{
		"-C", string(r),
		"-c", "core.quotepath=off", "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false",
	}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// names splits git's NUL-separated list of paths.
func names(out string) []string {
	var list []string
	for _, n := range strings.Split(out, "\x00") {
		if n != "" {
			list = append(list, n)
		}
	}
	return list
}

// removedLinesByFile lists, for each contract file the working tree changes
// relative to base, the lines of the base it removes or changes.
func removedLinesByFile(g gitRepo, base string) (map[string]map[int]bool, error) {
	out, err := g.git("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", base)
	if err != nil {
		return nil, err
	}
	removed := map[string]map[int]bool{}
	for _, f := range names(out) {
		if !inSurface(f) {
			continue
		}
		// --text and --no-textconv, or a git attribute or a NUL byte makes
		// git print no hunks, and the file would seem to lose nothing.
		patch, err := g.git("diff", "--unified=0", "--text", "--no-textconv", "--no-color", "--no-renames", "--no-ext-diff", base, "--", f)
		if err != nil {
			return nil, err
		}
		removed[f] = map[int]bool{}
		for _, n := range removedLines(patch) {
			removed[f][n] = true
		}
	}
	return removed, nil
}

var hunk = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+`)

// removedLines lists the line numbers, in the old file, a zero-context patch
// of one file removes.
func removedLines(patch string) []int {
	var lines []int
	for _, l := range strings.Split(patch, "\n") {
		m := hunk.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		start, _ := strconv.Atoi(m[1])
		count := 1
		if m[2] != "" {
			count, _ = strconv.Atoi(m[2])
		}
		for i := 0; i < count; i++ {
			lines = append(lines, start+i)
		}
	}
	return lines
}

// unitsAtBase lists the units of every contract file at base, in file and
// line order.
func unitsAtBase(g gitRepo, base string) ([]unit, error) {
	out, err := g.git("ls-tree", "-r", "-z", "--name-only", base)
	if err != nil {
		return nil, err
	}
	files := slices.DeleteFunc(names(out), func(p string) bool { return !inSurface(p) })
	sort.Strings(files)
	contents, err := g.blobs(base, files)
	if err != nil {
		return nil, err
	}
	var units []unit
	for i, f := range files {
		units = append(units, parseUnits(f, contents[i])...)
	}
	return units, nil
}

// blobs reads files at rev with one git process, in the order given, rather
// than one process per file: the contract is a hundred files.
func (r gitRepo) blobs(rev string, files []string) ([]string, error) {
	var in strings.Builder
	for _, f := range files {
		in.WriteString(rev + ":" + f + "\n")
	}
	cmd := exec.Command("git", "-C", string(r), "cat-file", "--batch")
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	cmd.Stdin = strings.NewReader(in.String())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	out := stdout.Bytes()
	contents := make([]string, len(files))
	for i, f := range files {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			return nil, fmt.Errorf("git cat-file --batch: no answer for %s", f)
		}
		fields := strings.Fields(string(out[:nl]))
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("git cat-file --batch: cannot read %s at %s: %s", f, rev, out[:nl])
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || nl+1+size > len(out) {
			return nil, fmt.Errorf("git cat-file --batch: bad answer for %s: %s", f, out[:nl])
		}
		contents[i] = string(out[nl+1 : nl+1+size])
		out = out[nl+1+size+1:]
	}
	return contents, nil
}

// counts is how often each unit id occurs in the contract, in all of it and
// in each file (keyed by file, a NUL, and the id).
type counts struct {
	total  map[string]int
	byFile map[string]int
}

// countNow counts each unit id across the units of the contract in the working
// tree.
func countNow(g gitRepo) (counts, error) {
	out, err := g.git("ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate")
	if err != nil {
		return counts{}, err
	}
	c := counts{map[string]int{}, map[string]int{}}
	for _, f := range names(out) {
		if !inSurface(f) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(string(g), filepath.FromSlash(f)))
		if err != nil {
			continue // deleted in the working tree
		}
		for _, u := range parseUnits(f, string(content)) {
			c.total[u.id()]++
			c.byFile[f+"\x00"+u.id()]++
		}
	}
	return c, nil
}

// normalise strips the comment marker a line starts with (//, --, #) and
// collapses its whitespace, so that re-indenting a line leaves it the same. It strips one marker: what follows it
// may start with a marker of its own, such as the flag in "// --version 2",
// and re-wrapping a comment must not change it.
func normalise(line string) string {
	s := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(s, "//"):
		s = strings.TrimLeft(s, "/")
	case strings.HasPrefix(s, "--"):
		s = strings.TrimLeft(s, "-")
	case strings.HasPrefix(s, "#"):
		s = strings.TrimLeft(s, "#")
	}
	return strings.Join(strings.Fields(s), " ")
}

// hasContent reports whether s has a letter or a digit.
func hasContent(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

var (
	listMarker = regexp.MustCompile(`^(?:>\s*)*(?:(?:[-*+]|\d+[.)])\s+)?`)
	sentence   = regexp.MustCompile(`[.!?]["')\]]*\s+`)
)

// parseUnits splits a whole file into units. In Markdown a paragraph is one
// line, and its units are its sentences and the cells of a table row. In
// anything else a line of code is a unit, and a run of whole-line comments
// (//, --, #) is joined, so a sentence that wraps is one unit; a comment line
// with nothing to read ends the paragraph. Text with no letter or digit is
// no unit.
func parseUnits(file, content string) []unit {
	lines := strings.Split(content, "\n")
	if strings.HasSuffix(file, ".md") {
		return markdownUnits(file, lines)
	}
	var units []unit
	var para []commentLine
	flush := func() {
		units = append(units, commentUnits(file, para)...)
		para = nil
	}
	for i, l := range lines {
		t := strings.TrimSpace(l)
		n := normalise(t)
		switch {
		case isComment(t) && hasContent(n):
			para = append(para, commentLine{i + 1, t, n})
		case isComment(t):
			flush()
		default:
			flush()
			if hasContent(n) {
				units = append(units, unit{file: file, first: i + 1, last: i + 1, text: t, key: n, code: true})
			}
		}
	}
	flush()
	return units
}

func isComment(t string) bool {
	return strings.HasPrefix(t, "//") || strings.HasPrefix(t, "--") || strings.HasPrefix(t, "#")
}

// commentLine is a whole-line comment: its line number, as written, and
// without its markers.
type commentLine struct {
	line      int
	raw, text string
}

// commentUnits splits a paragraph of comment lines into its sentences. A
// sentence that is the whole of one line shows as that line, markers
// included.
func commentUnits(file string, para []commentLine) []unit {
	if len(para) == 0 {
		return nil
	}
	parts := make([]string, len(para))
	starts := make([]int, len(para))
	at := 0
	for i, c := range para {
		parts[i], starts[i] = c.text, at
		at += len(c.text) + 1
	}
	joined := strings.Join(parts, " ")
	lineAt := func(off int) int {
		i := 0
		for i+1 < len(starts) && starts[i+1] <= off {
			i++
		}
		return i
	}
	var units []unit
	for _, sp := range sentenceSpans(joined) {
		s := joined[sp[0]:sp[1]]
		if !hasContent(s) {
			continue
		}
		f, l := lineAt(sp[0]), lineAt(sp[1]-1)
		text := s
		if f == l && s == para[f].text {
			text = para[f].raw
		}
		units = append(units, unit{file: file, first: para[f].line, last: para[l].line, text: text, key: s})
	}
	return units
}

func markdownUnits(file string, lines []string) []unit {
	var units []unit
	for i, line := range lines {
		n := normalise(line)
		if !hasContent(n) {
			continue
		}
		n = listMarker.ReplaceAllString(n, "")
		var pieces []string
		if strings.HasPrefix(n, "|") {
			pieces = strings.Split(strings.Trim(n, "|"), "|")
		} else {
			pieces = []string{n}
		}
		for _, p := range pieces {
			p = strings.TrimSpace(p)
			for _, sp := range sentenceSpans(p) {
				if s := p[sp[0]:sp[1]]; hasContent(s) {
					units = append(units, unit{file: file, first: i + 1, last: i + 1, text: s, key: s})
				}
			}
		}
	}
	return units
}

// abbreviation matches a word that is initials with full stops, such as "e.g"
// or "i.e", which does not end a sentence. A word that merely has a full stop
// inside, such as "domain-model.md" or "1.2", does.
var abbreviation = regexp.MustCompile(`^\pL(?:\.\pL)+$`)

// sentenceSpans splits a paragraph after each full stop, question mark or
// exclamation mark followed by a space, except after an abbreviation such as
// "e.g.". It returns the byte range of each sentence.
func sentenceSpans(p string) [][2]int {
	var out [][2]int
	add := func(a, b int) {
		for a < b && p[a] == ' ' {
			a++
		}
		for b > a && p[b-1] == ' ' {
			b--
		}
		if a < b {
			out = append(out, [2]int{a, b})
		}
	}
	from := 0
	for _, m := range sentence.FindAllStringIndex(p, -1) {
		head := strings.TrimRight(p[from:m[0]+1], " ")
		word := head[strings.LastIndex(head, " ")+1:]
		if abbreviation.MatchString(strings.TrimLeft(strings.TrimRight(word, ".!?"), "(\"'[")) {
			continue
		}
		add(from, m[1])
		from = m[1]
	}
	add(from, len(p))
	return out
}

// block is one fenced quote in an explanation, and the prose after it.
type block struct {
	file  string
	keys  map[string]bool // the keys of the units it quotes
	prose string
}

// explanations reads the files under model-changes/ that the working tree
// adds or modifies relative to base. One an earlier change added explains
// nothing now.
func explanations(g gitRepo, base string) ([]block, error) {
	out, err := g.git("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--diff-filter=AM", base, "--", explanationDir)
	if err != nil {
		return nil, err
	}
	files := names(out)
	out, err = g.git("ls-files", "-z", "--others", "--exclude-standard", "--", explanationDir)
	if err != nil {
		return nil, err
	}
	files = append(files, names(out)...)
	slices.Sort(files)
	files = slices.Compact(files)
	var blocks []block
	for _, f := range files {
		if path.Dir(f) != explanationDir || !strings.HasSuffix(f, ".md") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(string(g), filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		blocks = append(blocks, parseBlocks(f, string(content))...)
	}
	return blocks, nil
}

var heading = regexp.MustCompile(`^#{1,6}(\s|$)`)

// parseBlocks reads the fenced quotes of an explanation, and after each the
// prose up to the next fence. Headings are not prose.
func parseBlocks(file, content string) []block {
	var blocks []block
	var quote, prose []string
	fence := ""
	open := false
	flush := func() {
		if open {
			blocks = append(blocks, block{file, quotedKeys(quote), strings.Join(prose, "\n")})
		}
	}
	for _, l := range strings.Split(content, "\n") {
		t := strings.TrimSpace(l)
		marker := ""
		for _, m := range []string{"```", "~~~"} {
			if strings.HasPrefix(t, m) {
				marker = m
			}
		}
		switch {
		case fence != "":
			if marker == fence && strings.Trim(t, fence[:1]) == "" {
				fence = ""
				continue
			}
			quote = append(quote, t)
		case marker != "":
			flush()
			fence, open = marker, true
			quote, prose = nil, nil
		case t != "" && !heading.MatchString(t):
			prose = append(prose, t)
		}
	}
	flush()
	return blocks
}

// quotedKeys is the keys of the units a fence quotes. A fence does not say
// what it was copied from, so it is read as code, as Markdown, and as one
// paragraph whose wrapped lines lost their comment markers.
func quotedKeys(lines []string) map[string]bool {
	text := strings.Join(lines, "\n")
	units := append(parseUnits("fence", text), parseUnits("fence.md", text)...)
	joined := make([]string, len(lines))
	for i, l := range lines {
		joined[i] = normalise(l)
	}
	units = append(units, parseUnits("fence.md", strings.Join(joined, " "))...)
	keys := map[string]bool{}
	for _, u := range units {
		keys[u.key] = true
	}
	return keys
}

// explainedBy names the file whose explanation covers u: a fence quoting its
// text, followed by prose that is not a TODO. It returns "" when none does.
func explainedBy(blocks []block, u unit) string {
	for _, b := range blocks {
		if b.keys[u.key] && hasContent(b.prose) && !strings.Contains(b.prose, "TODO") {
			return b.file
		}
	}
	return ""
}

// blameLine is who last changed a line at the base.
type blameLine struct {
	author, sha, date, subject string
}

// blameFile blames every line of file at base, ignoring whitespace. A file
// that cannot be blamed has no entries.
func blameFile(g gitRepo, base, file string) map[int]blameLine {
	out, err := g.git("blame", "-w", "--line-porcelain", base, "--", file)
	if err != nil {
		return nil
	}
	lines := map[int]blameLine{}
	header := regexp.MustCompile(`^([0-9a-f]{40}) \d+ (\d+)`)
	var cur blameLine
	final := 0
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(l, "\t"):
			lines[final] = cur
		case header.MatchString(l):
			m := header.FindStringSubmatch(l)
			cur = blameLine{sha: m[1][:7]}
			final, _ = strconv.Atoi(m[2])
		case strings.HasPrefix(l, "author "):
			cur.author = strings.TrimPrefix(l, "author ")
		case strings.HasPrefix(l, "author-time "):
			secs, _ := strconv.ParseInt(strings.TrimPrefix(l, "author-time "), 10, 64)
			cur.date = time.Unix(secs, 0).UTC().Format("2006-01-02")
		case strings.HasPrefix(l, "summary "):
			cur.subject = strings.TrimPrefix(l, "summary ")
		}
	}
	return lines
}

// commitsOf lists who last changed the lines of units, each distinct commit
// once, in line order.
func commitsOf(blame map[int]blameLine, units []unit) []blameLine {
	var out []blameLine
	seen := map[string]bool{}
	for _, u := range units {
		for n := u.first; n <= u.last; n++ {
			if b, ok := blame[n]; ok && !seen[b.sha] {
				seen[b.sha] = true
				out = append(out, b)
			}
		}
	}
	return out
}
