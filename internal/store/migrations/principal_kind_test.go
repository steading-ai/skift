package migrations_test

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/store/migrations"
	"github.com/steading-ai/skift/internal/testsupport"
)

// insertEventAs appends an event by a principal, recorded as kind.
func insertEventAs(ctx context.Context, db *pgxpool.Pool, org, principal, kind string) error {
	_, err := db.Exec(ctx, `
		INSERT INTO events (id, org_id, principal_id, principal_kind, identity_scheme, policy_version, op)
		VALUES ($1, $2, $3, $4, 'unix', 'sha256:spec', 'create_project')`, newULID(), org, principal, kind)
	return err
}

// insertDenialAs records a refusal of a principal, recorded as kind.
func insertDenialAs(ctx context.Context, db *pgxpool.Pool, org, principal, kind string) error {
	_, err := db.Exec(ctx, `
		INSERT INTO policy_denials (id, org_id, principal_id, principal_kind, identity_scheme, op, reasons, policy_version)
		VALUES ($1, $2, $3, $4, 'unix', 'hold_node', ARRAY['only a user may hold'], 'sha256:spec')`, newULID(), org, principal, kind)
	return err
}

var _ = Describe("The orchestrator principal kind", Label(testsupport.DBLabel), func() {
	const widened = int64(30)

	It("is accepted wherever a principal's kind is recorded, and an unknown kind is still refused", func(ctx SpecContext) {
		db := pg.Database(ctx)
		org := newOrg(ctx, db)
		orchestrator := newPrincipal(ctx, db, org, "orchestrator")
		Expect(insertEventAs(ctx, db, org, orchestrator, "orchestrator")).To(Succeed())
		Expect(insertDenialAs(ctx, db, org, orchestrator, "orchestrator")).To(Succeed())

		_, err := db.Exec(ctx, `INSERT INTO principals (id, org_id, kind) VALUES ($1, $2, 'robot')`, newULID(), org)
		Expect(err).To(HavePgCode(checkViolation))
		Expect(insertEventAs(ctx, db, org, orchestrator, "robot")).To(HavePgCode(checkViolation))
		Expect(insertDenialAs(ctx, db, org, orchestrator, "robot")).To(HavePgCode(checkViolation))
	})

	It("refuses to migrate down once an orchestrator exists, and changes nothing", func(ctx SpecContext) {
		db := pg.Database(ctx)
		m, err := migrations.Open(ctx, db.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(m.Close)

		By("given an orchestrator with an event and a denial")
		org := newOrg(ctx, db)
		orchestrator := newPrincipal(ctx, db, org, "orchestrator")
		Expect(insertEventAs(ctx, db, org, orchestrator, "orchestrator")).To(Succeed())
		Expect(insertDenialAs(ctx, db, org, orchestrator, "orchestrator")).To(Succeed())
		Expect(m.DownTo(ctx, widened)).To(Succeed())
		before := schema(ctx, db)

		By("when the schema is taken to the version before the kind")
		err = m.DownTo(ctx, widened-1)

		By("then it fails on the check, and the schema and the history stand")
		Expect(err).To(MatchError(ContainSubstring("principals_kind_check")))
		Expect(m.Version(ctx)).To(Equal(widened))
		Expect(schema(ctx, db)).To(Equal(before))
		Expect(insertEventAs(ctx, db, org, orchestrator, "orchestrator")).To(Succeed())
	})
})
