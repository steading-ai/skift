package admin_test

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/admin"
	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// counts is how many organizations, principals, and identities a database
// holds: what an idempotent bootstrap must leave unchanged.
type counts struct{ orgs, principals, identities int }

func countRows(ctx context.Context, db *pgxpool.Pool) counts {
	GinkgoHelper()
	var c counts
	Expect(db.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM organizations),
		(SELECT count(*) FROM principals),
		(SELECT count(*) FROM principal_identities)`).Scan(&c.orgs, &c.principals, &c.identities)).To(Succeed())
	return c
}

var _ = Describe("Bootstrap", Label(testsupport.DBLabel), func() {
	const uid = 1000
	params := admin.BootstrapParams{OrgName: "acme", UID: uid}

	It("creates the organization, a user principal, and its unix identity from nothing", func(ctx SpecContext) {
		db := pg.Database(ctx)
		out, err := admin.Bootstrap(ctx, store.FromPool(db), params)
		Expect(err).NotTo(HaveOccurred())

		Expect(out.Organization.Created).To(BeTrue())
		Expect(out.Organization.Name).To(Equal("acme"))
		Expect(out.Principal.Created).To(BeTrue())
		Expect(out.Principal.Kind).To(Equal("user"))
		Expect(out.Principal.Identities).To(Equal([]admin.BootstrappedIdentity{{Scheme: "unix", Value: "1000", Created: true}}))

		By("and the identity resolves to the principal the way the socket's interceptor does")
		svc := domain.NewService(store.FromPool(db), pol)
		p, err := svc.PrincipalByIdentity(ctx, "unix", "1000")
		Expect(err).NotTo(HaveOccurred())
		Expect(p.ID).To(Equal(out.Principal.ID))
		Expect(p.OrgID).To(Equal(out.Organization.ID))
		Expect(countRows(ctx, db)).To(Equal(counts{1, 1, 1}))
	})

	It("Scenario: Bootstrap is safe against an already-seeded database", func(ctx SpecContext) {
		db := pg.Database(ctx)

		By("given a database that has already been bootstrapped")
		first, err := admin.Bootstrap(ctx, store.FromPool(db), params)
		Expect(err).NotTo(HaveOccurred())
		before := countRows(ctx, db)

		By("when bootstrap is run again with the same user id")
		second, err := admin.Bootstrap(ctx, store.FromPool(db), params)

		By("then it succeeds, reports the same rows as found, and the counts are unchanged")
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Organization.ID).To(Equal(first.Organization.ID))
		Expect(second.Principal.ID).To(Equal(first.Principal.ID))
		Expect(second.Organization.Created).To(BeFalse())
		Expect(second.Principal.Created).To(BeFalse())
		Expect(countRows(ctx, db)).To(Equal(before))
	})

	It("adds a second principal to the same organization for a second uid", func(ctx SpecContext) {
		db := pg.Database(ctx)
		first, err := admin.Bootstrap(ctx, store.FromPool(db), params)
		Expect(err).NotTo(HaveOccurred())
		second, err := admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: 1001})
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Organization.ID).To(Equal(first.Organization.ID))
		Expect(second.Organization.Created).To(BeFalse())
		Expect(second.Principal.ID).NotTo(Equal(first.Principal.ID))
		Expect(second.Principal.Created).To(BeTrue())
		Expect(countRows(ctx, db)).To(Equal(counts{1, 2, 2}))
	})

	It("refuses to move an identity held in another organization", func(ctx SpecContext) {
		db := pg.Database(ctx)
		_, err := admin.Bootstrap(ctx, store.FromPool(db), params)
		Expect(err).NotTo(HaveOccurred())
		before := countRows(ctx, db)
		_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "other", UID: uid})
		Expect(err).To(MatchError(admin.ErrIdentityElsewhere))
		By("and the transaction rolled back, so no second organization was left behind")
		Expect(countRows(ctx, db)).To(Equal(before))
	})

	Describe("with a tailscale node", func() {
		const node = "nAbCdEfGh11CNTRL"
		withNode := admin.BootstrapParams{OrgName: "acme", UID: uid, TailscaleNode: node}

		It("Scenario: The uid's principal is reached from the tailnet too", func(ctx SpecContext) {
			db := pg.Database(ctx)

			By("given a database bootstrapped for the uid alone")
			first, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())

			By("when bootstrap runs again for the same uid with a tailscale node")
			out, err := admin.Bootstrap(ctx, store.FromPool(db), withNode)
			Expect(err).NotTo(HaveOccurred())

			By("then the same principal holds both identities, and only the tailscale one is new")
			Expect(out.Principal.ID).To(Equal(first.Principal.ID))
			Expect(out.Principal.Created).To(BeFalse())
			Expect(out.Principal.Identities).To(Equal([]admin.BootstrappedIdentity{
				{Scheme: "unix", Value: "1000"},
				{Scheme: "tailscale", Value: node, Created: true},
			}))
			svc := domain.NewService(store.FromPool(db), pol)
			p, err := svc.PrincipalByIdentity(ctx, "tailscale", node)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.ID).To(Equal(first.Principal.ID))
			Expect(countRows(ctx, db)).To(Equal(counts{1, 1, 2}))
		})

		It("Scenario: Bootstrap with a node is safe to repeat", func(ctx SpecContext) {
			db := pg.Database(ctx)

			By("given a database bootstrapped with the node")
			first, err := admin.Bootstrap(ctx, store.FromPool(db), withNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Principal.Identities).To(HaveLen(2))
			before := countRows(ctx, db)

			By("when bootstrap runs again with the same arguments")
			second, err := admin.Bootstrap(ctx, store.FromPool(db), withNode)

			By("then it succeeds, reports both identities as found, and the counts are unchanged")
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Principal.ID).To(Equal(first.Principal.ID))
			Expect(second.Principal.Identities).To(Equal([]admin.BootstrappedIdentity{
				{Scheme: "unix", Value: "1000"},
				{Scheme: "tailscale", Value: node},
			}))
			Expect(countRows(ctx, db)).To(Equal(before))
		})

		It("refuses to move a node held by another principal", func(ctx SpecContext) {
			db := pg.Database(ctx)
			_, err := admin.Bootstrap(ctx, store.FromPool(db), withNode)
			Expect(err).NotTo(HaveOccurred())
			before := countRows(ctx, db)
			_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: 1001, TailscaleNode: node})
			Expect(err).To(MatchError(admin.ErrIdentityHeld))
			By("and the transaction rolled back, so the second uid's principal was not left behind")
			Expect(countRows(ctx, db)).To(Equal(before))
		})
	})

	It("refuses a kind that is none of user, agent and orchestrator", func(ctx SpecContext) {
		db := pg.Database(ctx)
		_, err := admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: uid, Kind: "service"})
		Expect(err).To(MatchError(admin.ErrUnsupportedKind))
		Expect(countRows(ctx, db)).To(Equal(counts{}))
	})

	It("refuses to turn an agent into an orchestrator, or the reverse", func(ctx SpecContext) {
		db := pg.Database(ctx)
		_, err := admin.Bootstrap(ctx, store.FromPool(db), params)
		Expect(err).NotTo(HaveOccurred())
		for uid, kinds := range map[uint32][2]string{
			65533: {admin.KindAgent, admin.KindOrchestrator},
			65532: {admin.KindOrchestrator, admin.KindAgent},
		} {
			_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: uid, Kind: kinds[0]})
			Expect(err).NotTo(HaveOccurred())
			before := countRows(ctx, db)
			_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: uid, Kind: kinds[1]})
			Expect(err).To(MatchError(admin.ErrKindMismatch))
			Expect(countRows(ctx, db)).To(Equal(before))
		}
	})

	describeWorkerKind := func(kind string) {
		const node = "nWorkerNode1CNTRL"
		worker := admin.BootstrapParams{OrgName: "acme", UID: 65533, Kind: kind}

		It("creates the principal in an existing organization", func(ctx SpecContext) {
			db := pg.Database(ctx)
			first, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())

			out, err := admin.Bootstrap(ctx, store.FromPool(db), worker)
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Organization.ID).To(Equal(first.Organization.ID))
			Expect(out.Organization.Created).To(BeFalse())
			Expect(out.Principal.Kind).To(Equal(kind))
			Expect(out.Principal.Created).To(BeTrue())
			Expect(out.Principal.ID).NotTo(Equal(first.Principal.ID))
			Expect(countRows(ctx, db)).To(Equal(counts{1, 2, 2}))
		})

		It("is safe to repeat", func(ctx SpecContext) {
			db := pg.Database(ctx)
			_, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())
			first, err := admin.Bootstrap(ctx, store.FromPool(db), worker)
			Expect(err).NotTo(HaveOccurred())
			before := countRows(ctx, db)

			second, err := admin.Bootstrap(ctx, store.FromPool(db), worker)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Principal.ID).To(Equal(first.Principal.ID))
			Expect(second.Principal.Kind).To(Equal(kind))
			Expect(second.Principal.Created).To(BeFalse())
			Expect(countRows(ctx, db)).To(Equal(before))
		})

		It("refuses it when the organization does not exist, and creates nothing", func(ctx SpecContext) {
			db := pg.Database(ctx)
			_, err := admin.Bootstrap(ctx, store.FromPool(db), worker)
			Expect(err).To(MatchError(admin.ErrOrganizationRequired))
			Expect(countRows(ctx, db)).To(Equal(counts{}))
		})

		It("refuses it for a uid that already belongs to a user, and changes nothing", func(ctx SpecContext) {
			db := pg.Database(ctx)
			_, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())
			before := countRows(ctx, db)

			_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: uid, Kind: kind})
			Expect(err).To(MatchError(admin.ErrKindMismatch))
			Expect(countRows(ctx, db)).To(Equal(before))
		})

		It("refuses a rerun without a kind against an existing one, and does not promote it", func(ctx SpecContext) {
			db := pg.Database(ctx)
			_, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())
			made, err := admin.Bootstrap(ctx, store.FromPool(db), worker)
			Expect(err).NotTo(HaveOccurred())
			before := countRows(ctx, db)

			_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: worker.UID})
			Expect(err).To(MatchError(admin.ErrKindMismatch))
			Expect(countRows(ctx, db)).To(Equal(before))
			var stored string
			Expect(db.QueryRow(ctx, `SELECT kind FROM principals WHERE id = $1`, made.Principal.ID).Scan(&stored)).To(Succeed())
			Expect(stored).To(Equal(kind))
		})

		It("Scenario: A worker's tailnet node is bound to the worker, not to the person", func(ctx SpecContext) {
			db := pg.Database(ctx)
			By("given a person bootstrapped with uid 1000")
			person, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())

			By("when the worker is bootstrapped with its own uid and a tailnet node")
			out, err := admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: worker.UID, Kind: kind, TailscaleNode: node})
			Expect(err).NotTo(HaveOccurred())

			By("then the node resolves to the worker")
			svc := domain.NewService(store.FromPool(db), pol)
			p, err := svc.PrincipalByIdentity(ctx, "tailscale", node)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.ID).To(Equal(out.Principal.ID))
			Expect(p.ID).NotTo(Equal(person.Principal.ID))
			Expect(p.Kind).To(Equal(kind))
		})

		It("refuses to bind its node through the person's uid, and binds nothing", func(ctx SpecContext) {
			db := pg.Database(ctx)
			_, err := admin.Bootstrap(ctx, store.FromPool(db), params)
			Expect(err).NotTo(HaveOccurred())
			before := countRows(ctx, db)

			_, err = admin.Bootstrap(ctx, store.FromPool(db), admin.BootstrapParams{OrgName: "acme", UID: uid, Kind: kind, TailscaleNode: node})
			Expect(err).To(MatchError(admin.ErrKindMismatch))
			Expect(countRows(ctx, db)).To(Equal(before))
		})
	}
	Describe("with --kind agent", func() { describeWorkerKind(admin.KindAgent) })
	Describe("with --kind orchestrator", func() { describeWorkerKind(admin.KindOrchestrator) })

	It("converges when several bootstraps race", func(ctx SpecContext) {
		db := pg.Database(ctx)
		const runs = 8
		results := make(chan admin.Bootstrapped, runs)
		var wg sync.WaitGroup
		for range runs {
			wg.Go(func() {
				defer GinkgoRecover()
				out, err := admin.Bootstrap(ctx, store.FromPool(db), params)
				Expect(err).NotTo(HaveOccurred())
				results <- out
			})
		}
		wg.Wait()
		close(results)
		ids := map[[2]string]bool{}
		for out := range results {
			ids[[2]string{out.Organization.ID, out.Principal.ID}] = true
		}
		Expect(ids).To(HaveLen(1), "every run must report the same organization and principal")
		Expect(countRows(ctx, db)).To(Equal(counts{1, 1, 1}))
	})
})
