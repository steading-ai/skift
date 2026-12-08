package cli_test

import (
	"bytes"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/cli"
	"github.com/steading-ai/skift/internal/client"
)

var _ = Describe("skift hook session-start", Label("unit"), func() {
	var (
		s      *stub
		socket string
	)

	// sessionStart runs the hook as Claude Code does, with its JSON input
	// on stdin.
	sessionStart := func(socket, cwd string, args ...string) result {
		GinkgoHelper()
		input, err := json.Marshal(map[string]string{"session_id": "abc", "hook_event_name": "SessionStart", "source": "startup", "cwd": cwd})
		Expect(err).NotTo(HaveOccurred())
		r := result{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
		r.code = cli.Run(append([]string{"--socket", socket}, append(args, "hook", "session-start")...), bytes.NewReader(input), r.stdout, r.stderr)
		return r
	}

	// checkout makes a git checkout whose remotes are the URLs given.
	checkout := func(remotes ...string) string {
		GinkgoHelper()
		dir := GinkgoT().TempDir()
		git := func(args ...string) {
			GinkgoHelper()
			out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "--quiet")
		for i, r := range remotes {
			name := "origin"
			if i > 0 {
				name = "upstream"
			}
			git("remote", "add", name, r)
		}
		return dir
	}

	BeforeEach(func() {
		for _, k := range []string{client.EnvConfig, client.EnvSocket, client.EnvAddress, client.EnvProject} {
			GinkgoT().Setenv(k, "")
		}
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		s = newStub()
		socket = serve(s)
	})

	DescribeTable("matches a checkout's remote to a project's vcs_url",
		func(remote, vcsURL string, match bool) {
			Expect(cli.RemoteKey(remote) == cli.RemoteKey(vcsURL)).To(Equal(match))
			Expect(cli.RemoteKey(vcsURL)).NotTo(BeEmpty())
		},
		Entry("the same URL", "https://github.com/o/r.git", "https://github.com/o/r.git", true),
		Entry("without .git", "https://github.com/o/r", "https://github.com/o/r.git", true),
		Entry("scp-like ssh", "git@github.com:o/r.git", "https://github.com/o/r.git", true),
		Entry("an ssh URL", "ssh://git@github.com/o/r.git", "https://github.com/o/r.git", true),
		Entry("a trailing slash", "https://github.com/o/r/", "https://github.com/o/r.git", true),
		Entry("the host in another case", "https://GitHub.com/o/r.git", "https://github.com/o/r.git", true),
		Entry("another repository", "https://github.com/o/r2.git", "https://github.com/o/r.git", false),
		Entry("another host", "https://gitlab.com/o/r.git", "https://github.com/o/r.git", false),
	)

	It("has no key for a remote without a host", func() {
		Expect(cli.RemoteKey("/srv/git/r.git")).To(BeEmpty())
		Expect(cli.RemoteKey("")).To(BeEmpty())
	})

	It("Scenario: A session in a project's repository hears what is ready", func() {
		By("given the project skift has vcs_url https://github.com/steading-ai/skift.git")
		s.newProject("other", "Other").VcsUrl = "https://github.com/steading-ai/other.git"
		s.newProject("skift", "skift").VcsUrl = "https://github.com/steading-ai/skift.git"

		By("and four of its nodes are ready, one at p1")
		for _, title := range []string{"One", "Two", "Three", "Four"} {
			s.newNode(title)
		}
		s.nodes[2].Priority = skiftv1.Priority_PRIORITY_P1

		By("and a checkout whose origin is git@github.com:steading-ai/skift.git, and a fork's upstream")
		dir := checkout("git@github.com:someone/fork.git", "git@github.com:steading-ai/skift.git")

		By("when a session starts in that checkout")
		r := sessionStart(socket, dir)

		By("then the agent's context holds one line saying four nodes are ready in skift, one at p1")
		Expect(r.code).To(Equal(0), r.stderr.String())
		Expect(r.stdout.String()).To(Equal("skift: 4 nodes ready for an agent in skift, 1 of them p0 or p1.\n"))
		sent := last[*skiftv1.ReadyRequest](s)
		Expect(sent.GetFilter().GetProjects()).To(ConsistOf("skift"))
		Expect(sent.GetFilter().GetAssigneeKind()).To(Equal(skiftv1.AssigneeKind_ASSIGNEE_KIND_AGENT), "a gate is a person's work, not an agent's")
	})

	It("matches a remote as git resolves it, through an insteadOf alias", func() {
		s.newProject("skift", "skift").VcsUrl = "https://github.com/steading-ai/skift.git"
		s.newNode("One")
		dir := checkout("gh:steading-ai/skift.git")
		out, err := exec.Command("git", "-C", dir, "config", "url.git@github.com:.insteadOf", "gh:").CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		r := sessionStart(socket, dir)

		Expect(r.code).To(Equal(0), r.stderr.String())
		Expect(r.stdout.String()).To(Equal("skift: 1 node ready for an agent in skift.\n"))
	})

	It("names the configured project without consulting the checkout's remotes", func() {
		s.newProject("skift", "skift").VcsUrl = "https://github.com/steading-ai/skift.git"
		s.newNode("One")
		dir := checkout("git@github.com:steading-ai/skift.git")

		r := sessionStart(socket, dir, "--project", "platform")

		Expect(r.code).To(Equal(0), r.stderr.String())
		Expect(r.stdout.String()).To(Equal("skift: 1 node ready for an agent in platform.\n"))
		Expect(count[*skiftv1.ListProjectsRequest](s)).To(BeZero(), "the remotes were matched against the projects anyway")
		Expect(last[*skiftv1.ReadyRequest](s).GetFilter().GetProjects()).To(ConsistOf("platform"))
	})

	It("says so when nothing is ready", func() {
		r := sessionStart(socket, GinkgoT().TempDir(), "--project", "platform")
		Expect(r.code).To(Equal(0), r.stderr.String())
		Expect(r.stdout.String()).To(Equal("skift: nothing ready for an agent in platform.\n"))
	})

	Describe("Scenario: A session elsewhere is told nothing", func() {
		BeforeEach(func() {
			s.newProject("skift", "skift").VcsUrl = "https://github.com/steading-ai/skift.git"
			s.newNode("One")
		})

		It("prints nothing for a checkout of a repository no project delivers to", func() {
			r := sessionStart(socket, checkout("https://github.com/someone/else.git"))
			Expect(r.code).To(Equal(0), r.stderr.String())
			Expect(r.stdout.String()).To(BeEmpty())
			Expect(count[*skiftv1.ReadyRequest](s)).To(BeZero())
		})

		It("prints nothing for a directory that is not a checkout", func() {
			r := sessionStart(socket, GinkgoT().TempDir())
			Expect(r.code).To(Equal(0), r.stderr.String())
			Expect(r.stdout.String()).To(BeEmpty())
		})

		It("prints nothing for a directory that does not exist", func() {
			r := sessionStart(socket, filepath.Join(GinkgoT().TempDir(), "gone"))
			Expect(r.code).To(Equal(0), r.stderr.String())
			Expect(r.stdout.String()).To(BeEmpty())
		})
	})

	Describe("Scenario: An unreachable service does not slow the session", func() {
		It("prints nothing and exits 0 when nothing listens", func() {
			r := sessionStart(filepath.Join(GinkgoT().TempDir(), "absent.sock"), GinkgoT().TempDir(), "--project", "platform")
			Expect(r.code).To(Equal(0))
			Expect(r.stdout.String()).To(BeEmpty())
			Expect(r.stderr.String()).To(ContainSubstring("skift hook session-start"))
		})

		It("prints nothing and exits 0 within its timeout when the service never answers", func() {
			By("given a socket that accepts connections and never answers")
			path := filepath.Join(GinkgoT().TempDir(), "silent.sock")
			l, err := net.Listen("unix", path)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(l.Close)
			go func() {
				for {
					conn, err := l.Accept()
					if err != nil {
						return
					}
					DeferCleanup(conn.Close)
				}
			}()

			By("when a session starts")
			started := time.Now()
			r := sessionStart(path, GinkgoT().TempDir(), "--project", "platform", "--timeout", "300ms")

			By("then the hook prints nothing and exits 0 before its deadline")
			Expect(time.Since(started)).To(BeNumerically("<", 2*time.Second))
			Expect(r.code).To(Equal(0))
			Expect(r.stdout.String()).To(BeEmpty())
		})
	})

	It("is what the plugin's SessionStart hook runs at startup, resume and clear", func() {
		var found bool
		for _, g := range readPluginHooks().Hooks["SessionStart"] {
			for _, h := range g.Hooks {
				if h.Type != "command" {
					continue
				}
				found = true
				Expect(g.Matcher).To(Equal("startup|resume|clear"))
				Expect(h.Command).To(Equal("skift"))
				Expect(h.Args).To(Equal([]string{"hook", "session-start"}), "exec form: no shell between Claude Code and skift")
				Expect(h.Timeout).To(BeNumerically(">", 2), "the hook's timeout must outlast the command's own default of 2s")
			}
		}
		Expect(found).To(BeTrue(), "no SessionStart command hook runs skift hook session-start")
	})
})
