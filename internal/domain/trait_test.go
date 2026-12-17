package domain_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// onlyTrue is a votes schema: a vote is true, and a key is no email
// address.
const onlyTrue = `{"properties": {"key": {"not": {"pattern": "@"}}, "value": {"const": true}}}`

// trait declares a namespace with a summary and, when it is not empty, a
// schema.
func trait(namespace, schema string) domain.Trait {
	t := domain.Trait{Namespace: namespace, Summary: "What " + namespace + " is for."}
	if schema != "" {
		t.Schema = json.RawMessage(schema)
	}
	return t
}

var _ = Describe("Traits", Label(testsupport.DBLabel), func() {
	var (
		g     *graph
		svc   *domain.Service
		user  domain.Actor
		agent domain.Actor
	)

	// declare replaces the platform project's traits as actor.
	declare := func(ctx context.Context, actor domain.Actor, requestID string, traits ...domain.Trait) (*domain.Project, error) {
		if traits == nil {
			traits = []domain.Trait{}
		}
		return svc.UpdateProject(ctx, g.org, actor, domain.UpdateProject{RequestID: requestID, Project: "platform", Traits: &traits})
	}
	declared := func(p *domain.Project) []string {
		GinkgoHelper()
		traits, err := domain.ProjectTraits(p)
		Expect(err).NotTo(HaveOccurred())
		out := []string{}
		for _, t := range traits {
			out = append(out, t.Namespace)
		}
		return out
	}

	BeforeEach(func(ctx SpecContext) {
		s := store.FromPool(pg.Database(ctx))
		g = newGraph(ctx, s)
		svc = domain.NewService(s, pol)
		user, agent = g.principal(ctx), g.agent(ctx)
		g.mustApply(ctx, agent, "file", create("report", "The CLI's errors name no flag"))
	})

	It("lets a user declare, replace and clear a project's traits, and refuses an agent", func(ctx SpecContext) {
		By("when a user declares a trait")
		p, err := declare(ctx, user, "t-1", trait(votes, onlyTrue))
		Expect(err).NotTo(HaveOccurred())
		Expect(declared(p)).To(Equal([]string{votes}))
		Expect(g.eventsFor(ctx, "t-1")).To(HaveLen(1))

		By("then declaring the same traits again records nothing")
		_, err = declare(ctx, user, "t-2", trait(votes, onlyTrue))
		Expect(err).NotTo(HaveOccurred())
		Expect(g.eventsFor(ctx, "t-2")).To(BeEmpty())

		By("and a new list replaces the old one whole")
		p, err = declare(ctx, user, "t-3", trait("stead.ing/plan", ""), trait(votes, ""))
		Expect(err).NotTo(HaveOccurred())
		Expect(declared(p)).To(Equal([]string{"stead.ing/plan", votes}))

		By("and an agent may not change them")
		_, err = declare(ctx, agent, "t-4")
		var denial *domain.Denial
		Expect(err).To(BeAssignableToTypeOf(denial))

		By("and an empty list clears them")
		p, err = declare(ctx, user, "t-5")
		Expect(err).NotTo(HaveOccurred())
		Expect(declared(p)).To(BeEmpty())
		Expect(g.eventsFor(ctx, "t-5")).To(HaveLen(1))
	})

	It("refuses a declaration it could not apply, and records nothing", func(ctx SpecContext) {
		long := make([]domain.Trait, domain.MaxTraitsPerProject+1)
		for i := range long {
			long[i] = trait("stead.ing/t"+strings.Repeat("x", i), "")
		}
		for _, bad := range [][]domain.Trait{
			{trait(votes, `{"pattern": "("}`)},
			{trait(votes, `{"$ref": "https://example.com/vote.json"}`)},
			{trait(votes, `{"minimum": "none"}`)},
			{trait(votes, ""), trait(votes, "")},
			{trait("votes", "")},
			{trait("skift.stead.ing/votes", "")},
			{{Namespace: votes}},
			{{Namespace: votes, Summary: "One line,\nthen another."}},
			{{Namespace: votes, Summary: strings.Repeat("x", 201)}},
		} {
			_, err := declare(ctx, user, "bad", bad...)
			Expect(err).To(MatchError(ContainSubstring("trait")), "%+v", bad)
		}
		_, err := declare(ctx, user, "bad", long...)
		Expect(err).To(MatchError(ContainSubstring(string(domain.LimitTraitsPerProject))))
		_, err = declare(ctx, user, "bad", domain.Trait{Namespace: votes, Summary: "Votes.", Guide: strings.Repeat("x", domain.MaxTraitGuideBytes+1)})
		Expect(err).To(MatchError(ContainSubstring(string(domain.LimitTraitGuideBytes))))
		Expect(g.eventsFor(ctx, "bad")).To(BeEmpty())
	})

	Describe("Scenario: A schema types a vote", func() {
		It("refuses an entry its trait's schema does not admit, naming the trait, the key and the failure", func(ctx SpecContext) {
			By(`given project "platform" declares "stead.ing/votes" with a schema allowing only true`)
			_, err := declare(ctx, user, "t-1", trait(votes, onlyTrue))
			Expect(err).NotTo(HaveOccurred())

			By(`when an agent sets "stead.ing/votes" key "s1" to 3`)
			_, err = g.apply(ctx, agent, "vote", setEntry("#1", votes, "s1", 3))

			By(`then the patch is refused naming "stead.ing/votes"`)
			var refused *domain.EntrySchemaError
			Expect(err).To(BeAssignableToTypeOf(&domain.OpError{}))
			Expect(errors.As(err, &refused)).To(BeTrue(), "%v", err)
			Expect(refused.Namespace).To(Equal(votes))
			Expect(refused.Key).To(Equal("s1"))
			Expect(err).To(MatchError(SatisfyAll(ContainSubstring(votes), ContainSubstring(`"s1"`), ContainSubstring("const"))))
			Expect(g.entries(ctx, "#1", "", nil, 10).Entries).To(BeEmpty())

			By("and the schema sees the key, so it can refuse one")
			_, err = g.apply(ctx, agent, "vote-email", setEntry("#1", votes, "someone@example.com", true))
			Expect(errors.As(err, &refused)).To(BeTrue(), "%v", err)

			By("and a vote it admits is stored")
			g.mustApply(ctx, agent, "vote-ok", setEntry("#1", votes, "s1", true))
			Expect(g.entries(ctx, "#1", votes, nil, 10).Entries).To(HaveLen(1))
		})
	})

	Describe("Scenario: An undeclared namespace is open", func() {
		It("stores any value in a namespace with no trait, or with a trait that has no schema", func(ctx SpecContext) {
			By(`given project "platform" declares no trait for "example.com/notes", and one with no schema`)
			_, err := declare(ctx, user, "t-1", trait(votes, onlyTrue), trait("stead.ing/plan", ""))
			Expect(err).NotTo(HaveOccurred())

			By(`when an agent sets "example.com/notes" key "k" to "anything", and a plan entry to an object`)
			g.mustApply(ctx, agent, "open",
				setEntry("#1", "example.com/notes", "k", "anything"),
				setEntry("#1", "stead.ing/plan", "estimate", map[string]any{"days": 3}),
			)

			By("then both entries are stored")
			Expect(g.entries(ctx, "#1", "", nil, 10).Entries).To(HaveLen(2))
		})
	})

	It("leaves stored entries alone when a trait changes, and checks the next write", func(ctx SpecContext) {
		By("given a vote of 3 stored while no trait is declared")
		g.mustApply(ctx, agent, "vote-1", setEntry("#1", votes, "s1", 3))

		By("when a trait allowing only true is declared")
		_, err := declare(ctx, user, "t-1", trait(votes, onlyTrue))
		Expect(err).NotTo(HaveOccurred())

		By("then the stored vote is untouched")
		stored := g.entries(ctx, "#1", votes, nil, 10).Entries
		Expect(stored).To(HaveLen(1))
		Expect(string(stored[0].Value)).To(Equal("3"))

		By("and the next write to it is checked against the schema in force")
		_, err = g.apply(ctx, agent, "vote-2", setEntry("#1", votes, "s1", 3))
		var refused *domain.EntrySchemaError
		Expect(errors.As(err, &refused)).To(BeTrue(), "%v", err)

		By("and removing it needs no schema's leave")
		g.mustApply(ctx, agent, "unvote", removeEntry("#1", votes, "s1"))
	})

	It("checks an entry against the traits of the node's own project, not the patch's", func(ctx SpecContext) {
		By("given a node in a second project that declares a strict trait, and none on the first")
		other, err := svc.CreateProject(ctx, g.org, user, domain.NewProject{RequestID: "o-1", Title: "Other"})
		Expect(err).NotTo(HaveOccurred())
		strict := []domain.Trait{trait(votes, onlyTrue)}
		_, err = svc.UpdateProject(ctx, g.org, user, domain.UpdateProject{RequestID: "o-2", Project: other.Slug, Traits: &strict})
		Expect(err).NotTo(HaveOccurred())
		_, err = g.applyPatch(ctx, user, domain.Patch{RequestID: "o-3", Project: other.Slug, Ops: []domain.Op{create("x", "Elsewhere")}})
		Expect(err).NotTo(HaveOccurred())

		By("when a patch on the first project sets entries on both nodes")
		_, err = g.apply(ctx, user, "both", setEntry("#1", votes, "s1", 3), setEntry(other.Slug+"#1", votes, "s1", 3))

		By("then the second project's trait refuses the entry on its node")
		var refused *domain.EntrySchemaError
		Expect(errors.As(err, &refused)).To(BeTrue(), "%v", err)
		var op *domain.OpError
		Expect(errors.As(err, &op)).To(BeTrue())
		Expect(op.Index).To(Equal(1))
	})
})
