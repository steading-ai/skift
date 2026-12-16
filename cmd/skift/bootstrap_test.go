package main_test

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/steading-ai/skift/internal/admin"
	"github.com/steading-ai/skift/internal/cli"
	"github.com/steading-ai/skift/internal/testsupport"
)

// principalRows is the count of principals and identities, read straight
// from the database.
func principalRows(ctx context.Context, url string) (principals, identities int) {
	GinkgoHelper()
	conn, err := pgx.Connect(ctx, url)
	Expect(err).NotTo(HaveOccurred())
	defer conn.Close(ctx) //nolint:errcheck // single-statement session
	Expect(conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM principals), (SELECT count(*) FROM principal_identities)`).
		Scan(&principals, &identities)).To(Succeed())
	return principals, identities
}

func bootstrapped(session *gexec.Session) admin.Bootstrapped {
	GinkgoHelper()
	var out admin.Bootstrapped
	Expect(json.Unmarshal(session.Out.Contents(), &out)).To(Succeed(), "stdout: %s", session.Out.Contents())
	return out
}

var _ = Describe("skift admin bootstrap", func() {
	It("Scenario: Bootstrap is safe against an already-seeded database", Label(testsupport.DBLabel), func(ctx SpecContext) {
		url := pg.Database(ctx).Config().ConnString()

		By("given a database that has already been bootstrapped")
		session := skift(binary, "admin", "bootstrap", "--database-url", url, "1000", "acme")
		Expect(session.ExitCode()).To(BeZero(), "stderr: %s", session.Err.Contents())
		first := bootstrapped(session)
		Expect(first.Organization.Created).To(BeTrue())
		Expect(first.Principal.Created).To(BeTrue())
		Expect(first.Principal.Kind).To(Equal("user"))
		Expect(first.Principal.Identities).To(Equal([]admin.BootstrappedIdentity{{Scheme: "unix", Value: "1000", Created: true}}))
		principals, identities := principalRows(ctx, url)
		Expect(principals).To(Equal(1))
		Expect(identities).To(Equal(1))

		By("when skift admin bootstrap is run again with the same user id")
		session = skift(binary, "admin", "bootstrap", "--database-url", url, "1000", "acme")

		By("then it exits zero and the principal count is unchanged")
		Expect(session.ExitCode()).To(BeZero(), "stderr: %s", session.Err.Contents())
		second := bootstrapped(session)
		Expect(second.Organization.ID).To(Equal(first.Organization.ID))
		Expect(second.Principal.ID).To(Equal(first.Principal.ID))
		Expect(second.Organization.Created).To(BeFalse())
		Expect(second.Principal.Created).To(BeFalse())
		principals, identities = principalRows(ctx, url)
		Expect(principals).To(Equal(1))
		Expect(identities).To(Equal(1))
	})

	It("refuses a uid held by a principal of another organization", Label(testsupport.DBLabel), func(ctx SpecContext) {
		url := pg.Database(ctx).Config().ConnString()
		Expect(skift(binary, "admin", "bootstrap", "--database-url", url, "1000", "acme").ExitCode()).To(BeZero())
		session := skift(binary, "admin", "bootstrap", "--database-url", url, "1000", "other")
		Expect(session.ExitCode()).To(Equal(cli.ExitFailure))
		Expect(string(session.Err.Contents())).To(ContainSubstring("another organization"))
	})

	It("binds a tailscale node to the uid's principal with --tailscale-node", Label(testsupport.DBLabel), func(ctx SpecContext) {
		url := pg.Database(ctx).Config().ConnString()
		session := skift(binary, "admin", "bootstrap", "--database-url", url, "--tailscale-node", "nAbCdEfGh11CNTRL", "1000", "acme")
		Expect(session.ExitCode()).To(BeZero(), "stderr: %s", session.Err.Contents())
		out := bootstrapped(session)
		Expect(out.Principal.Identities).To(ConsistOf(
			admin.BootstrappedIdentity{Scheme: "unix", Value: "1000", Created: true},
			admin.BootstrappedIdentity{Scheme: "tailscale", Value: "nAbCdEfGh11CNTRL", Created: true},
		))
		principals, identities := principalRows(ctx, url)
		Expect(principals).To(Equal(1))
		Expect(identities).To(Equal(2))

		By("and refuses the node for a different uid")
		session = skift(binary, "admin", "bootstrap", "--database-url", url, "--tailscale-node", "nAbCdEfGh11CNTRL", "1001", "acme")
		Expect(session.ExitCode()).To(Equal(cli.ExitFailure))
		Expect(string(session.Err.Contents())).To(ContainSubstring("another principal"))
	})

	for _, kind := range []string{admin.KindAgent, admin.KindOrchestrator} {
		It("creates a principal of the kind --kind "+kind+" names, in an existing organization", Label(testsupport.DBLabel), func(ctx SpecContext) {
			url := pg.Database(ctx).Config().ConnString()
			Expect(skift(binary, "admin", "bootstrap", "--database-url", url, "1000", "acme").ExitCode()).To(BeZero())

			session := skift(binary, "admin", "bootstrap", "--database-url", url, "--kind", kind, "--tailscale-node", "nWorkerNode1CNTRL", "65533", "acme")
			Expect(session.ExitCode()).To(BeZero(), "stderr: %s", session.Err.Contents())
			out := bootstrapped(session)
			Expect(out.Principal.Kind).To(Equal(kind))
			Expect(out.Principal.Created).To(BeTrue())
			principals, identities := principalRows(ctx, url)
			Expect(principals).To(Equal(2))
			Expect(identities).To(Equal(3))

			By("and a rerun without --kind refuses to report it as a user")
			session = skift(binary, "admin", "bootstrap", "--database-url", url, "65533", "acme")
			Expect(session.ExitCode()).To(Equal(cli.ExitFailure))
			Expect(string(session.Err.Contents())).To(ContainSubstring("another kind"))
		})

		It("refuses --kind "+kind+" for a new organization", Label(testsupport.DBLabel), func(ctx SpecContext) {
			url := pg.Database(ctx).Config().ConnString()
			session := skift(binary, "admin", "bootstrap", "--database-url", url, "--kind", kind, "65533", "acme")
			Expect(session.ExitCode()).To(Equal(cli.ExitFailure))
			Expect(string(session.Err.Contents())).To(ContainSubstring("first user"))
			principals, _ := principalRows(ctx, url)
			Expect(principals).To(BeZero())
		})
	}

	It("rejects a kind it does not create as a usage error", Label("unit"), func() {
		session := skift(binary, "admin", "bootstrap", "--database-url", unreachableDB, "--kind", "service", "1000", "acme")
		Expect(session.ExitCode()).To(Equal(cli.ExitUsage))
		Expect(string(session.Err.Contents())).To(ContainSubstring("the accepted values are user, agent, orchestrator"))
	})

	It("rejects a uid that is not a number as a usage error", Label("unit"), func() {
		session := skift(binary, "admin", "bootstrap", "--database-url", unreachableDB, "ivy", "acme")
		Expect(session.ExitCode()).To(Equal(cli.ExitUsage))
		Expect(string(session.Err.Contents())).To(ContainSubstring("not a numeric user id"))
	})
})
