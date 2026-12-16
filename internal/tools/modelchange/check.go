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
	"unicode/utf8"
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

// unit is one piece of the contract a change may have removed: a line, or in
// Markdown a sentence or table cell, at a line of a file at the base.
type unit struct {
	file string
	line int
	// text is what is shown; key is its normalised form, which units are
	// compared and explained by.
	text, key string
}

func (u unit) String() string { return fmt.Sprintf("%s:%d: %s", u.file, u.line, u.text) }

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

	removed, err := removedUnits(g, base)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	if len(removed) == 0 {
		return 0
	}

	baseCount, err := countAtBase(g, base, removed)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	nowCount, err := countNow(g, removed)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	var changed []unit
	for _, u := range removed {
		if baseCount[u.key]-nowCount[u.key] > 0 {
			baseCount[u.key]--
			changed = append(changed, u)
		}
	}
	if len(changed) == 0 {
		return 0
	}

	blocks, err := explanations(g, base)
	if err != nil {
		say("model-change: %v", err)
		return 1
	}
	var unexplained []unit
	var explained []string
	for _, u := range changed {
		if by := explainedBy(blocks, u); by != "" {
			explained = append(explained, fmt.Sprintf("  %s (%s)", u, by))
		} else {
			unexplained = append(unexplained, u)
		}
	}
	if len(unexplained) == 0 {
		say("model-change: %d removed or reworded lines of the contract, each explained:", len(explained))
		for _, l := range explained {
			say("%s", l)
		}
		return 0
	}

	say("model-change: %d removed or reworded lines of the contract have no explanation:", len(unexplained))
	blame := map[string]map[int]blameLine{}
	for _, u := range unexplained {
		say("  %s", u)
		if blame[u.file] == nil {
			blame[u.file] = blameFile(g, base, u.file)
		}
		if b, ok := blame[u.file][u.line]; ok {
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
	say("Add a model-changes/<slug>.md that quotes each line and says why it changes. This is a block to paste, then fill in:")
	say("")
	say("```")
	for _, u := range unexplained {
		say("%s", u.text)
	}
	say("```")
	say("")
	say("TODO: say what this meant, why it changes, and which ADR decides it")
	return 1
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

// surfaceAtBase lists the contract files in the tree of base.
func surfaceAtBase(g gitRepo, base string) ([]string, error) {
	out, err := g.git("ls-tree", "-r", "-z", "--name-only", base)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(names(out), func(p string) bool { return !inSurface(p) }), nil
}

// removedUnits lists the units on the lines of the contract the working tree
// removes or changes relative to base, in file and line order.
func removedUnits(g gitRepo, base string) ([]unit, error) {
	out, err := g.git("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", base)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range names(out) {
		if inSurface(f) {
			files = append(files, f)
		}
	}
	sort.Strings(files)
	var units []unit
	for _, f := range files {
		patch, err := g.git("diff", "--unified=0", "--no-color", "--no-renames", "--no-ext-diff", base, "--", f)
		if err != nil {
			return nil, err
		}
		content, err := g.git("show", base+":"+f)
		if err != nil {
			continue // not at the base: the change adds it
		}
		lines := strings.Split(content, "\n")
		for _, n := range removedLines(patch) {
			if n < 1 || n > len(lines) {
				continue
			}
			for _, u := range unitsOf(f, lines[n-1]) {
				u.file, u.line = f, n
				units = append(units, u)
			}
		}
	}
	return units, nil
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

// countAtBase counts, across the contract at base, each key of units.
func countAtBase(g gitRepo, base string, units []unit) (map[string]int, error) {
	files, err := surfaceAtBase(g, base)
	if err != nil {
		return nil, err
	}
	counts := newCounts(units)
	for _, f := range files {
		content, err := g.git("show", base+":"+f)
		if err != nil {
			return nil, err
		}
		counts.add(flatten(content))
	}
	return counts.n, nil
}

// countNow counts, across the contract in the working tree, each key of
// units.
func countNow(g gitRepo, units []unit) (map[string]int, error) {
	out, err := g.git("ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate")
	if err != nil {
		return nil, err
	}
	counts := newCounts(units)
	for _, f := range names(out) {
		if !inSurface(f) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(string(g), filepath.FromSlash(f)))
		if err != nil {
			continue // deleted in the working tree
		}
		counts.add(flatten(string(content)))
	}
	return counts.n, nil
}

type counter struct {
	keys []string
	n    map[string]int
}

func newCounts(units []unit) *counter {
	c := &counter{n: map[string]int{}}
	for _, u := range units {
		if _, ok := c.n[u.key]; !ok {
			c.n[u.key] = 0
			c.keys = append(c.keys, u.key)
		}
	}
	return c
}

func (c *counter) add(flat string) {
	for _, k := range c.keys {
		c.n[k] += occurrences(flat, k)
	}
}

// flatten is a file's lines, normalised and joined with spaces, so that text
// wrapped differently still contains the same units.
func flatten(content string) string {
	var parts []string
	for _, l := range strings.Split(content, "\n") {
		if n := normalise(l); n != "" {
			parts = append(parts, n)
		}
	}
	return strings.Join(parts, " ")
}

// normalise strips the comment markers a line starts with (//, --, #) and
// collapses its whitespace, so that re-indenting a line, or moving it into or
// out of a comment, leaves it the same.
func normalise(line string) string {
	s := strings.TrimSpace(line)
	for {
		switch {
		case strings.HasPrefix(s, "//"):
			s = strings.TrimLeft(s, "/")
		case strings.HasPrefix(s, "--"):
			s = strings.TrimLeft(s, "-")
		case strings.HasPrefix(s, "#"):
			s = strings.TrimLeft(s, "#")
		default:
			return strings.Join(strings.Fields(s), " ")
		}
		s = strings.TrimSpace(s)
	}
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

// hasContent reports whether s has a letter or a digit.
func hasContent(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// occurrences counts the non-overlapping places needle occurs in hay, not
// counting one that starts or ends inside a word.
func occurrences(hay, needle string) int {
	first, _ := utf8.DecodeRuneInString(needle)
	last, _ := utf8.DecodeLastRuneInString(needle)
	n, from := 0, 0
	for {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			return n
		}
		start, end := from+i, from+i+len(needle)
		ok := true
		if start > 0 && isWord(first) {
			r, _ := utf8.DecodeLastRuneInString(hay[:start])
			ok = !isWord(r)
		}
		if ok && end < len(hay) && isWord(last) {
			r, _ := utf8.DecodeRuneInString(hay[end:])
			ok = !isWord(r)
		}
		if ok {
			n++
			from = end
		} else {
			from = start + 1
		}
	}
}

var (
	listMarker = regexp.MustCompile(`^(?:>\s*)*(?:(?:[-*+]|\d+[.)])\s+)?`)
	sentence   = regexp.MustCompile(`[.!?]["')\]]*\s+`)
)

// unitsOf is the units of one line of file: the normalised line, or for
// Markdown, where a paragraph is one line, each of its sentences and each
// cell of a table row.
func unitsOf(file, line string) []unit {
	n := normalise(line)
	if !hasContent(n) {
		return nil
	}
	if !strings.HasSuffix(file, ".md") {
		return []unit{{text: strings.TrimSpace(line), key: n}}
	}
	n = listMarker.ReplaceAllString(n, "")
	var pieces []string
	if strings.HasPrefix(n, "|") {
		pieces = strings.Split(strings.Trim(n, "|"), "|")
	} else {
		pieces = []string{n}
	}
	var units []unit
	for _, p := range pieces {
		for _, s := range sentences(strings.TrimSpace(p)) {
			if hasContent(s) {
				units = append(units, unit{text: s, key: s})
			}
		}
	}
	return units
}

// sentences splits a paragraph after each full stop, question mark or
// exclamation mark followed by a space, except after an abbreviation such as
// "e.g.".
func sentences(p string) []string {
	var out []string
	from := 0
	for _, m := range sentence.FindAllStringIndex(p, -1) {
		head := strings.TrimRight(p[from:m[0]+1], " ")
		word := head[strings.LastIndex(head, " ")+1:]
		if strings.Contains(strings.TrimRight(word, ".!?"), ".") {
			continue
		}
		out = append(out, strings.TrimSpace(p[from:m[1]]))
		from = m[1]
	}
	if rest := strings.TrimSpace(p[from:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

// block is one fenced quote in an explanation, and the prose after it.
type block struct {
	file  string
	quote string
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
			blocks = append(blocks, block{file, strings.Join(quote, " "), strings.Join(prose, "\n")})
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
			if n := normalise(t); n != "" {
				quote = append(quote, n)
			}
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

// explainedBy names the file whose explanation covers u: a fence quoting its
// text, followed by prose that is not a TODO. It returns "" when none does.
func explainedBy(blocks []block, u unit) string {
	for _, b := range blocks {
		if occurrences(b.quote, u.key) > 0 && hasContent(b.prose) && !strings.Contains(b.prose, "TODO") {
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
