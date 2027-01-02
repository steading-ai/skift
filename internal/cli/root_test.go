package cli_test

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"

	"github.com/steading-ai/skift/internal/cli"
	"github.com/steading-ai/skift/internal/client"
	"github.com/steading-ai/skift/internal/version"
)

var _ = Describe("root command", Label("unit"), func() {
	var stdout, stderr *bytes.Buffer

	execute := func(args ...string) error {
		stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
		root := cli.NewRootCommand(stdout, stderr)
		// A nil slice makes cobra read os.Args, which under go test are the
		// test flags; always hand it an explicit list.
		root.SetArgs(append([]string{}, args...))
		return root.Execute()
	}

	It("prints help when run without a subcommand", func() {
		Expect(execute()).To(Succeed())
		Expect(stdout.String()).To(ContainSubstring("Available Commands:"))
	})

	It("reports the linked version through --version and the version command", func() {
		Expect(execute("--version")).To(Succeed())
		Expect(stdout.String()).To(ContainSubstring(version.String()))
		Expect(execute("version")).To(Succeed())
		Expect(stdout.String()).To(Equal("skift version " + version.String() + "\n"))
		Expect(execute("version", "now")).To(HaveOccurred(), "it takes no arguments")
	})

	It("wires the three faces of the binary and every CLI command", func() {
		root := cli.NewRootCommand(stdout, stderr)
		names := []string{}
		for _, c := range root.Commands() {
			names = append(names, c.Name())
		}
		Expect(names).To(ConsistOf("version", "doctor", "mcp", "serve", "admin",
			"project", "node", "patch", "create", "update", "link", "drop", "ready", "explain", "inputs",
			"claim", "heartbeat", "release", "complete", "estimate", "usage", "comment", "entry", "search", "events",
			"hold", "unhold", "focus", "hook"))
	})

	It("prints no secret from the environment in any command's help", func() {
		GinkgoT().Setenv("DATABASE_URL", "postgres://skift:hunter2-database@db/skift")
		GinkgoT().Setenv("TS_AUTHKEY", "hunter2-tailnet")
		var walk func(path []string, cmd *cobra.Command)
		walk = func(path []string, cmd *cobra.Command) {
			Expect(execute(append(slices.Clone(path), "--help")...)).To(Succeed())
			Expect(stdout.String()+stderr.String()).NotTo(ContainSubstring("hunter2"), "skift %v --help", path)
			for _, sub := range cmd.Commands() {
				walk(append(slices.Clone(path), sub.Name()), sub)
			}
		}
		walk(nil, cli.NewRootCommand(stdout, stderr))
	})

	It("still reads the database URL from the environment", func() {
		GinkgoT().Setenv("DATABASE_URL", unreachableDB)
		err := execute("admin", "jobs", "list")
		Expect(err).To(MatchError(ContainSubstring("skift admin jobs list:")))
		Expect(err).NotTo(MatchError(ContainSubstring("database URL is required")))
	})

	Describe("serve", func() {
		It("requires a database URL", func() {
			GinkgoT().Setenv("DATABASE_URL", "")
			err := execute("serve", "--socket", filepath.Join(GinkgoT().TempDir(), "skift.sock"))
			Expect(err).To(MatchError(ContainSubstring("database URL is required")))
		})

		It("rejects a socket mode that is not octal permissions", func() {
			err := execute("serve",
				"--socket", filepath.Join(GinkgoT().TempDir(), "skift.sock"),
				"--database-url", "postgres://127.0.0.1:1/skift",
				"--socket-mode", "rw-rw----")
			Expect(err).To(MatchError(ContainSubstring("--socket-mode")))
		})

		It("rejects an unknown log level", func() {
			err := execute("serve", "--database-url", "postgres://127.0.0.1:1/skift", "--log-level", "loud")
			Expect(err).To(MatchError(ContainSubstring("--log-level")))
		})
	})

	Describe("admin jobs", func() {
		It("requires a database URL", func() {
			GinkgoT().Setenv("DATABASE_URL", "")
			err := execute("admin", "jobs", "list")
			Expect(err).To(MatchError(ContainSubstring("database URL is required")))
		})

		It("rejects an unknown log level", func() {
			err := execute("admin", "jobs", "list", "--database-url", "postgres://127.0.0.1:1/skift", "--log-level", "loud")
			Expect(err).To(MatchError(ContainSubstring("--log-level")))
		})

		It("runs exactly one named job", func() {
			err := execute("admin", "jobs", "run", "--database-url", "postgres://127.0.0.1:1/skift")
			Expect(err).To(HaveOccurred())
			err = execute("admin", "jobs", "run", "expire-leases", "now", "--database-url", "postgres://127.0.0.1:1/skift")
			Expect(err).To(HaveOccurred())
		})

		It("reports a database it cannot reach, and prints nothing", func() {
			err := execute("admin", "jobs", "list", "--database-url", unreachableDB)
			Expect(err).To(MatchError(ContainSubstring("skift admin jobs list:")))
			Expect(stdout.String()).To(BeEmpty())
		})
	})

	It("renders an error it already shaped as itself, and a bare reference without a project as usage", func() {
		shaped := &cli.Error{Code: "failed_precondition", Message: "the lease is gone"}
		Expect(shaped.Error()).To(Equal("the lease is gone"))
		Expect(cli.ToError(shaped)).To(BeIdenticalTo(shaped))
		Expect(cli.ToError(errors.New("plain")).Code).To(Equal("unknown"))

		GinkgoT().Setenv(client.EnvProject, "")
		GinkgoT().Setenv(client.EnvConfig, "")
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
		code := cli.Run([]string{"--socket", filepath.Join(GinkgoT().TempDir(), "none.sock"), "node", "show", "#1"}, strings.NewReader(""), stdout, stderr)
		Expect(code).To(Equal(cli.ExitUsage))
		Expect(stderr.String()).To(ContainSubstring("a bare #number reference needs a project"))
	})

	It("rejects unknown subcommands", func() {
		Expect(execute("bogus")).To(HaveOccurred())
	})
})
