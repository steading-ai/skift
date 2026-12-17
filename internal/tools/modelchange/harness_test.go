package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	. "github.com/onsi/gomega"
)

// sandbox is a throwaway repository with one commit that is also
// origin/main, so a run compares whatever is committed or edited after it
// with that commit. Its methods return errors rather than asserting, so
// workers on other goroutines can use it.
type sandbox struct{ dir string }

func (s sandbox) gitE(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{
		"-C", s.dir,
		"-c", "user.name=Ada Lovelace", "-c", "user.email=ada@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null",
		"-c", "maintenance.auto=false",
	}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// mustGit runs git and fails the spec when it fails.
func (s sandbox) mustGit(args ...string) string {
	out, err := s.gitE(args...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return out
}

func (s sandbox) writeE(files map[string]string) error {
	for rel, content := range files {
		p := filepath.Join(s.dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s sandbox) mustWrite(files map[string]string) {
	ExpectWithOffset(1, s.writeE(files)).To(Succeed())
}

// newSandbox makes the repository in dir: files committed once, a remote,
// and refs/remotes/origin/main at that commit.
func newSandbox(dir string, files map[string]string) (sandbox, error) {
	s := sandbox{dir}
	if _, err := s.gitE("init", "--quiet", "--initial-branch=main"); err != nil {
		return s, err
	}
	if err := s.writeE(files); err != nil {
		return s, err
	}
	for _, args := range [][]string{
		{"add", "--all"},
		{"commit", "--quiet", "--message", "feat: the contract"},
		{"remote", "add", "origin", "https://example.invalid/skift.git"},
		{"update-ref", "refs/remotes/origin/main", "HEAD"},
	} {
		if _, err := s.gitE(args...); err != nil {
			return s, err
		}
	}
	return s, nil
}

func (s sandbox) mustNew(files map[string]string) sandbox {
	n, err := newSandbox(s.dir, files)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return n
}

// check runs the tool over the sandbox as it is.
func (s sandbox) check() (int, string) {
	var out bytes.Buffer
	code := run(config{root: s.dir, base: "origin/main"}, &out)
	return code, out.String()
}

// try commits edits on top of origin/main, runs the tool, and puts the
// sandbox back, so one sandbox serves many runs. Committing, rather than
// leaving the edits in the working tree, makes it the shape of a branch.
func (s sandbox) try(edits map[string]string) (code int, out string, err error) {
	defer func() {
		_, rerr := s.gitE("reset", "--hard", "--quiet", "origin/main")
		if err == nil {
			err = rerr
		}
	}()
	if err = s.writeE(edits); err != nil {
		return
	}
	if _, err = s.gitE("add", "--all"); err != nil {
		return
	}
	if _, err = s.gitE("commit", "--quiet", "--message", "fix: an edit"); err != nil {
		return
	}
	code, out = s.check()
	return
}

// span is a range of lines, first to last.
type span [2]int

var reportLine = regexp.MustCompile(`^  (\S+):([0-9,-]+): `)

// reported reads the file:lines entries of the unexplained list of out.
func reported(out string) map[string][]span {
	found := map[string][]span{}
	in := false
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasSuffix(l, "with no explanation:"):
			in = true
		case !in:
		case l == "" || l == "explained:":
			return found
		default:
			m := reportLine.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			for _, label := range strings.Split(m[2], ",") {
				a, b, _ := strings.Cut(label, "-")
				first, _ := strconv.Atoi(a)
				last := first
				if b != "" {
					last, _ = strconv.Atoi(b)
				}
				found[m[1]] = append(found[m[1]], span{first, last})
			}
		}
	}
	return found
}

func covered(spans []span, line int) bool {
	for _, s := range spans {
		if s[0] <= line && line <= s[1] {
			return true
		}
	}
	return false
}

// mustCommit writes files and commits them all.
func (s sandbox) mustCommit(subject string, files map[string]string) {
	s.mustWrite(files)
	s.mustGit("add", "--all")
	s.mustGit("commit", "--quiet", "--message", subject)
}
