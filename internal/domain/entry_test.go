package domain_test

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/internal/domain"
	"github.com/steading-ai/skift/internal/store"
	"github.com/steading-ai/skift/internal/testsupport"
)

// setEntry is a set_entry operation.
func setEntry(node, namespace, key string, value any) domain.Op {
	return domain.Op{SetEntry: &domain.SetEntry{Node: node, Namespace: namespace, Key: key, Value: value}}
}

// removeEntry is a remove_entry operation.
func removeEntry(node, namespace, key string) domain.Op {
	return domain.Op{RemoveEntry: &domain.RemoveEntry{Node: node, Namespace: namespace, Key: key}}
}

// entries reads a page of a node's entries, of one namespace when it is
// not empty, in a transaction of its own.
func (g *graph) entries(ctx context.Context, ref, namespace string, after *domain.EntryCursor, pageSize int) *domain.EntryPage {
	GinkgoHelper()
	var page *domain.EntryPage
	Expect(g.s.WithTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
		page, err = domain.ListEntries(ctx, tx, g.org, g.id(ref), namespace, after, pageSize)
		return err
	})).To(Succeed())
	return page
}

// entryCounts reads how many entries each node holds per namespace, by
// reference, leaving out a node that holds none.
func (g *graph) entryCounts(ctx context.Context, refs ...string) map[string][]domain.EntryCount {
	GinkgoHelper()
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, g.id(ref))
	}
	var counts map[string][]domain.EntryCount
	Expect(g.s.WithTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
		counts, err = domain.CountEntries(ctx, tx, g.org, ids)
		return err
	})).To(Succeed())
	byRef := map[string][]domain.EntryCount{}
	for _, ref := range refs {
		if c, ok := counts[g.id(ref)]; ok {
			byRef[ref] = c
		}
	}
	return byRef
}

const votes = "stead.ing/votes"

var _ = Describe("Entries", Label(testsupport.DBLabel), func() {
	var (
		g      *graph
		filer  domain.Actor
		agentA domain.Actor
		agentB domain.Actor
	)

	BeforeEach(func(ctx SpecContext) {
		g = newGraph(ctx, store.FromPool(pg.Database(ctx)))
		filer, agentA, agentB = g.agent(ctx), g.agent(ctx), g.agent(ctx)
		By("given a node filed by an agent")
		g.mustApply(ctx, filer, "file", create("report", "The CLI's errors name no flag"))
	})

	Describe("Scenario: Two voters vote on one report", func() {
		It("records each vote under its own key, attributed to its voter, with no lease", func(ctx SpecContext) {
			By(`when agent A sets "stead.ing/votes" key "a" to true`)
			a := g.mustApply(ctx, agentA, "vote-a", setEntry("#1", votes, "a", true))
			By(`and agent B sets "stead.ing/votes" key "b" to true`)
			g.mustApply(ctx, agentB, "vote-b", setEntry("#1", votes, "b", true))

			By(`then the node has 2 entries in "stead.ing/votes"`)
			Expect(g.entryCounts(ctx, "#1")["#1"]).To(Equal([]domain.EntryCount{{Namespace: votes, Entries: 2}}))
			page := g.entries(ctx, "#1", "", nil, 0)
			Expect(page.Entries).To(HaveLen(2))
			Expect(page.Entries[0].WrittenBy).To(Equal(agentA.PrincipalID))
			Expect(page.Entries[1].WrittenBy).To(Equal(agentB.PrincipalID))
			Expect(page.Next).To(BeNil())

			By("and each vote wrote one set_entry event carrying the entry")
			Expect(a.Events).To(HaveLen(1))
			Expect(a.Events[0].Op).To(Equal(domain.OpSetEntry))
			Expect(a.Events[0].Before).To(BeNil())
			Expect(changedValue(a.Events[0].After)).To(BeTrue())
		})
	})

	Describe("Scenario: A retried vote changes nothing", func() {
		It("writes no event when the value is the one stored, whoever sends it", func(ctx SpecContext) {
			By(`given agent A has set "stead.ing/votes" key "a" to true`)
			g.mustApply(ctx, agentA, "vote-a", setEntry("#1", votes, "a", true))

			By("when agent A sets it to true again under a new request id")
			again := g.mustApply(ctx, agentA, "vote-a-again", setEntry("#1", votes, "a", true))

			By("then no event is written, and the entry stands as it was")
			Expect(again.Events).To(BeEmpty())
			stands := g.entries(ctx, "#1", votes, nil, 0).Entries
			Expect(stands).To(HaveLen(1))
			Expect(stands[0].WrittenBy).To(Equal(agentA.PrincipalID))

			By("and the same value from another principal changes nothing either")
			Expect(g.mustApply(ctx, agentB, "vote-a-by-b", setEntry("#1", votes, "a", true)).Events).To(BeEmpty())
		})

		It("compares values as JSON, not as text", func(ctx SpecContext) {
			g.mustApply(ctx, agentA, "plan", setEntry("#1", "stead.ing/plan", "estimate", map[string]any{"days": 3, "basis": "two spikes"}))
			again := g.mustApply(ctx, agentA, "plan-again", setEntry("#1", "stead.ing/plan", "estimate", map[string]any{"basis": "two spikes", "days": 3}))
			Expect(again.Events).To(BeEmpty())
		})
	})

	Describe("Scenario: An agent cannot take another's vote away", func() {
		BeforeEach(func(ctx SpecContext) {
			By(`given agent A has set "stead.ing/votes" key "a" to true`)
			g.mustApply(ctx, agentA, "vote-a", setEntry("#1", votes, "a", true))
		})

		It("refuses agent B removing or replacing it, and lets a user", func(ctx SpecContext) {
			By("when agent B removes it")
			_, err := g.apply(ctx, agentB, "unvote-a", removeEntry("#1", votes, "a"))
			By("then the patch is refused by policy")
			Expect(asDenial(err)).NotTo(BeNil(), "%v", err)

			_, err = g.apply(ctx, agentB, "revote-a", setEntry("#1", votes, "a", false))
			Expect(asDenial(err)).NotTo(BeNil(), "%v", err)
			Expect(g.entryCounts(ctx, "#1")["#1"]).To(Equal([]domain.EntryCount{{Namespace: votes, Entries: 1}}))

			By("and a user may")
			removed := g.mustApply(ctx, g.principal(ctx), "user-unvote-a", removeEntry("#1", votes, "a"))
			Expect(removed.Events).To(HaveLen(1))
			Expect(removed.Events[0].Op).To(Equal(domain.OpRemoveEntry))
			Expect(removed.Events[0].After).To(BeNil())
			Expect(g.entryCounts(ctx, "#1")).To(BeEmpty())
		})

		It("lets agent A replace and remove its own", func(ctx SpecContext) {
			replaced := g.mustApply(ctx, agentA, "revote-a", setEntry("#1", votes, "a", false))
			Expect(replaced.Events).To(HaveLen(1))
			Expect(changedValue(replaced.Events[0].Before)).To(BeTrue())
			Expect(changedValue(replaced.Events[0].After)).To(BeFalse())
			g.mustApply(ctx, agentA, "unvote-a", removeEntry("#1", votes, "a"))
			Expect(g.entryCounts(ctx, "#1")).To(BeEmpty())
		})
	})

	Describe("Scenario: A value over the ceiling is refused", func() {
		It("names the ceiling before the patch touches the graph", func(ctx SpecContext) {
			By("when an entry is set with a value larger than EntryValueBytes")
			big := strings.Repeat("x", domain.MaxEntryValueBytes)
			_, err := g.apply(ctx, agentA, "too-big", setEntry("#1", votes, "a", big))
			By("then the patch is refused with a limit error naming the ceiling")
			asLimitError(err, domain.LimitEntryValueBytes)
			Expect(g.entryCounts(ctx, "#1")).To(BeEmpty())
		})
	})

	It("refuses a malformed namespace, a malformed key, and a null value before touching the graph", func(ctx SpecContext) {
		for _, op := range []domain.Op{
			setEntry("#1", "votes", "a", true),
			setEntry("#1", "Stead.ing/votes", "a", true),
			setEntry("#1", "stead.ing/", "a", true),
			setEntry("#1", "stead.ing/-votes", "a", true),
			setEntry("#1", "stead..ing/votes", "a", true),
			setEntry("#1", "stead.ing/"+strings.Repeat("v", 64), "a", true),
			removeEntry("#1", "votes", "a"),
		} {
			_, err := g.apply(ctx, agentA, "bad-namespace", op)
			Expect(err).To(MatchError(domain.ErrEntryNamespace), "%+v", op)
		}
		for _, prefix := range []string{"skift.stead.ing", "x.skift.stead.ing"} {
			_, err := g.apply(ctx, agentA, "reserved", setEntry("#1", prefix+"/votes", "a", true))
			Expect(err).To(MatchError(domain.ErrEntryNamespaceReserved))
		}
		for _, key := range []string{"", "line\nbreak", strings.Repeat("k", 257), "\xff"} {
			_, err := g.apply(ctx, agentA, "bad-key", setEntry("#1", votes, key, true))
			Expect(err).To(MatchError(domain.ErrEntryKey), "%q", key)
		}
		_, err := g.apply(ctx, agentA, "null", setEntry("#1", votes, "a", nil))
		Expect(err).To(MatchError(domain.ErrEntryValueRequired))
		Expect(g.entryCounts(ctx, "#1")).To(BeEmpty())
	})

	It("accepts a namespace at its bounds and any JSON value", func(ctx SpecContext) {
		for i, value := range []any{true, 0.5, "text", []any{1, "two"}, map[string]any{"nested": map[string]any{"ok": true}}} {
			g.mustApply(ctx, agentA, "value-"+string(rune('a'+i)), setEntry("#1", "a-1.example.com/x_y.z-"+strings.Repeat("n", 40), string(rune('a'+i)), value))
		}
		page := g.entries(ctx, "#1", "", nil, 0)
		Expect(page.Entries).To(HaveLen(5))
		Expect(string(page.Entries[3].Value)).To(MatchJSON(`[1, "two"]`))
	})

	It("leaves only the entries that stand after a patch that sets and removes", func(ctx SpecContext) {
		r := g.mustApply(ctx, agentA, "set-then-remove",
			setEntry("#1", votes, "a", true), setEntry("#1", votes, "b", true), removeEntry("#1", votes, "a"))
		Expect(keys(g.entries(ctx, "#1", votes, nil, 0).Entries)).To(Equal([]string{"b"}))
		Expect(r.Events).To(HaveLen(3))
	})

	It("refuses removing an entry that does not exist, naming it", func(ctx SpecContext) {
		_, err := g.apply(ctx, agentA, "remove-absent", removeEntry("#1", votes, "nobody"))
		Expect(err).To(MatchError(domain.ErrEntryNotFound))
		Expect(err).To(MatchError(ContainSubstring(`stead.ing/votes "nobody"`)))
	})

	It("keeps each node's entries apart, and counts them per node", func(ctx SpecContext) {
		g.mustApply(ctx, filer, "file-2", create("other", "The MCP tool names no node"))
		g.mustApply(ctx, agentA, "votes", setEntry("#1", votes, "a", true), setEntry("#2", votes, "a", true), setEntry("#2", votes, "b", true))
		g.mustApply(ctx, agentA, "unvote", removeEntry("#2", votes, "a"))

		Expect(g.entryCounts(ctx, "#1", "#2")).To(Equal(map[string][]domain.EntryCount{
			"#1": {{Namespace: votes, Entries: 1}},
			"#2": {{Namespace: votes, Entries: 1}},
		}))
		Expect(keys(g.entries(ctx, "#2", votes, nil, 0).Entries)).To(Equal([]string{"b"}))
	})

	It("pages a node's entries in namespace and key order, of one namespace when asked", func(ctx SpecContext) {
		g.mustApply(ctx, agentA, "many",
			setEntry("#1", votes, "c", true), setEntry("#1", votes, "a", true), setEntry("#1", votes, "b", true),
			setEntry("#1", "stead.ing/plan", "deadline", "2027-01-31"))
		Expect(g.entryCounts(ctx, "#1")["#1"]).To(Equal([]domain.EntryCount{
			{Namespace: "stead.ing/plan", Entries: 1}, {Namespace: votes, Entries: 3},
		}))

		first := g.entries(ctx, "#1", votes, nil, 2)
		Expect(keys(first.Entries)).To(Equal([]string{"a", "b"}))
		Expect(first.Next).To(Equal(&domain.EntryCursor{Namespace: votes, Key: "b"}))
		second := g.entries(ctx, "#1", votes, first.Next, 2)
		Expect(keys(second.Entries)).To(Equal([]string{"c"}))
		Expect(second.Next).To(BeNil())

		all := g.entries(ctx, "#1", "", nil, 0)
		Expect(keys(all.Entries)).To(Equal([]string{"deadline", "a", "b", "c"}))
	})
})

// changedValue is the value of the entry an event's before or after
// records.
func changedValue(change []byte) any {
	GinkgoHelper()
	var entry struct{ Value any }
	Expect(json.Unmarshal(change, &entry)).To(Succeed())
	return entry.Value
}

// keys are the keys of entries, in order.
func keys(entries []store.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Key)
	}
	return out
}
