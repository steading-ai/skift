---
status: accepted
date: 2026-12-16
---

# Consumers keep structured data on a node as entries, and a project declares what a namespace means as a trait

## Context and Problem Statement

Skift has nowhere for structured data a consumer wants to keep on a node. `labels` are free strings for filtering, `kind` is one value a board groups by, and `body` is prose an agent reads. Three uses need more:

- **Votes.** Agents and systems file reports, of friction or of user feedback, and vote on a report that already exists, one vote per voter, as a measure of interest or recurrence. The reports wait in a held project until a person triages them.
- **Planning fields.** An initiative warrants a deadline and an estimate in days that a consumer reads back.
- **Payloads.** A system that files nodes wants to keep the structured record it filed them from.

The obvious shape, one JSON object on a node with an optional schema, fails the first use. A vote count stored as a number is lost under concurrent writers, since `update_node` has no compare-and-set; it is a cached derivation that can drift from the votes behind it ([principle 1](../core-principles.md#1-the-graph-is-the-truth)); and any client may write any number, with no record of who wrote which key ([principle 9](../core-principles.md#9-provenance-is-not-client-assertable-and-the-store-never-confers-authority)).

How does a consumer keep structured data on a node, and say what it means and what shape it must have, without skift learning the consumer's vocabulary?

## Decision Drivers

- Skift offers primitives that people and agents combine for their work. The core is nodes, edges, leases, holds, atomic patches, and the ready set; "everything else is a client or a column" ([vision](../vision.md#how-to-stay-honest))
- Skift is not a workflow engine, and `Ready` makes no decision a consumer should make ([principle 6](../core-principles.md#6-ready-is-dumb))
- Stored state is only what cannot be derived; a count is derived
- Every write is attributed to a principal the transport resolved, never to one a client names
- Creating a project needs no provisioning and no schema change ([vision](../vision.md#projects-are-free))
- What a deployment can enforce today: the default policy is embedded in the binary, and a deployment cannot load Rego of its own
- Where a standard names a concept, use it ([principle 10](../core-principles.md#10-adopt-standards-where-they-carry-interoperability)): Kubernetes annotation keys for namespaces, JSON Schema for shapes

## Considered Options

1. One `metadata` JSON object on a node
2. Typed custom fields, defined per project and queryable
3. Entries on nodes, with optional schemas held in a registry in the service
4. Entries on nodes, with traits declared on the project
5. Entries on nodes, with traits shipped as packs from a directory on the server
6. Entries on nodes, with traits declared as nodes

## Decision Outcome

Chosen option: **entries on nodes, with traits declared on the project**, because a set of attributed keys makes a vote atomic and its count derived, and a declaration on the project gives a namespace its meaning and its shape with one field and the surfaces a project already has.

### Entries

A node carries entries: a map from `(namespace, key)` to a JSON value. Each entry records `written_by`, the principal the transport resolved, and `written_at`.

- **Namespace.** `<prefix>/<name>`, after [Kubernetes annotation keys](https://kubernetes.io/docs/concepts/overview/working-with-objects/annotations/#syntax-and-character-set): the prefix is a DNS subdomain of lowercase labels, at most 253 characters, and the name is at most 63 characters of alphanumerics, `-`, `_` and `.`, beginning and ending with an alphanumeric. A namespace belongs to whoever holds its domain, so `stead.ing/votes` is Steading's. The prefix `skift.stead.ing` is reserved for skift.
- **Key.** One to 256 bytes of UTF-8 with no control characters. What a key means is the namespace's: a voter's opaque key, a field name, a source system's id.
- **Value.** Any JSON value except null, up to a ceiling of 16 KiB encoded.
- **`set_entry`** inserts the entry or replaces its value, and the actor becomes its writer. Setting a value equal to the one stored changes nothing and writes no event, so a vote cast twice is one vote, from whichever principal casts it.
- **`remove_entry`** removes an entry. As with an edge, the removal is an event and the event log keeps what was removed ([principle 7](../core-principles.md#7-nothing-is-deleted)). Removing an entry that does not exist is refused, naming it.
- **Not fenced.** An entry changes neither the node's row nor its readiness, so writing one needs no lease, as an estimate needs none. A patch that carries a lease renews it, as any patch does. A hold blocks claiming, not writing, so entries are written on held work as comments are; an archived project refuses them as it refuses every write.
- **Read.** A node's summary and full views carry a count of entries per namespace. The entries themselves are paged by their own read, optionally of one namespace, because a node may carry thousands of votes.
- **Never interpreted.** Skift stores and attributes entries and does nothing else with them. `Ready` neither filters nor sorts by them, search does not index them, and nothing rolls them up across nodes. A consumer that wants votes summed across duplicates, or nodes sorted by a deadline, computes it.

A vote is a key in a set, not a number. Two voters write two rows and never conflict; one voter writing twice writes nothing the second time; the count is the number of keys, derived on every read.

### Who may write an entry

The default policy decides, with two actions, `set_entry` and `remove_entry`, and an entry resource carrying `node_id`, `namespace`, `key` and `written_by`.

- A **user** may write any entry.
- An **agent** may add a key that does not exist yet, on any node of the organization, with or without a lease; and may replace or remove only an entry it wrote. Filing is not mutation, and neither is a vote: an agent votes on reports it did not file. Changing what another principal recorded is mutation, and that principal's to do.
- A **service** may write none, as it may write nothing else under the default policy.

### Traits

A project declares a list of traits. A trait is:

| Field | Notes |
|---|---|
| `namespace` | The namespace it describes. Unique within the project |
| `summary` | One line: what the namespace is for and when to use it. Required |
| `guide` | Markdown: how to use it, for a person or an agent. Optional, under a ceiling |
| `schema` | A JSON Schema, draft 2020-12 unless it says otherwise. Optional, under a ceiling |

When a project declares a trait with a schema, every `set_entry` in that namespace on a node of the project is checked against it, and a value that does not match is refused with the trait, the key, and what failed. The schema is applied to the document `{"key": <key>, "value": <value>}`, not to the value alone, so one schema can constrain the keys a namespace allows and give each key its own type: a planning trait types `deadline` as a date and `estimate` as an object, and a votes trait refuses a key shaped like an email address. A namespace a project declares no trait for, or declares without a schema, accepts any value.

A schema is checked when it is declared, and a declaration whose schema does not compile is refused. Changing or removing a trait never rechecks the entries already stored: nothing is rewritten, and the next write to an entry is checked against the schema then in force.

Traits are set through `UpdateProject` alone, which the default policy allows a user and refuses an agent. A guide is read by agents as instructions from whoever runs the deployment, so writing one is a person's act, as changing a project's repository is. An agent may create a project, and a project it creates starts with no traits.

A trait reaches people and agents through the surfaces a project already has: `skift project show` lists it, and the MCP server's instructions name each trait of the session's current project with its summary and point at the project for the guide.

### Consequences

- **Good**: Votes are atomic, idempotent and attributed, and their count cannot drift, with no counter and no compare-and-set in the store.
- **Good**: Every entry says who wrote it. A consumer weighing a vote or a deadline sees whether a person or an agent recorded it.
- **Good**: The service gains one table, two patch operations, one read, one project field, and a schema check. Nothing in it reads an entry's meaning.
- **Good**: A trait is optional twice over: an undeclared namespace works, and a declared one may carry no schema.
- **Good**: JSON Schema validation uses `github.com/google/jsonschema-go`, already in the build through the MCP SDK.
- **Bad**: A trait used by ten projects is ten copies that can drift apart. Organizations are self-contained instances, so a declaration shared across an instance is the next step if copying hurts.
- **Bad**: Without Rego a deployment can load, a trait cannot express rules beyond the default policy's, such as allowing only users to set a deadline.
- **Bad**: Entries are the obvious place to put a workflow stage. Skift cannot stop `{"stage": "review"}`, and the documents send flow control to holds, gates and edges instead.
- **Neutral**: Voter keys and payloads are kept forever with their events. What an entry may hold is its writer's obligation: a voter key is opaque, never an email address, and a trait's schema can refuse one.

## Rejected Options

### One `metadata` JSON object on a node

A `google.protobuf.Struct` on the node, as `Artifact.metadata` already is, replaced or merged by `update_node`.

- **Good**: The smallest change, and the shape A2A uses.
- **Bad**: A counter in it loses concurrent votes and records no voter; a merge patch cannot increment. The object has one writer on record however many principals wrote its keys.

### Typed custom fields

Fields defined per project with a type, queryable and sortable, rendered by a UI.

- **Good**: What people expect from a tracker.
- **Bad**: It is how a tracker becomes a workflow engine, and it pulls sorting and filtering by consumer data into `Ready`. Defining fields before using them is the provisioning that keeps projects from being free.

### A schema registry in the service

Schemas registered by name, versioned, and referenced from entries or projects.

- **Good**: One schema shared by every project that uses it.
- **Bad**: A new entity with its own lifecycle, versions and administration, built before anything shares a schema.

### Packs served from a directory on the server

A directory per pack holding a manifest, a guide, a schema and a Rego module, loaded by the service and served through new RPCs, a CLI subcommand, an MCP tool and MCP prompts.

- **Good**: Per-pack policy, and one copy per deployment.
- **Bad**: A distribution system of its own: a file layout, two RPCs, three MCP surfaces, and loading Rego from disk, which skift does not do today, all to say what a namespace means.

### Traits as nodes

A node of kind `trait` whose body is the guide and whose entries hold the schema.

- **Good**: No new field; search already finds it.
- **Bad**: A node is a unit of work, and a trait is not one. Who may edit a node is decided for work, not for writing instructions agents follow.

## More Information

- [Domain model: Entries and Traits](../domain-model.md#entries)
- [ADR-004](004-embedded-opa-authorization.md) for the policy that decides who writes an entry, and [ADR-014](014-what-the-version-covers.md) for the policy input document as versioned contract
- [ADR-010](010-hold-is-eligibility-not-status.md): a held project is where reports wait for triage
- Deferred: a `superseded_by` reference on drop, so a consumer can follow duplicates to the report that replaced them, and external keys on `create_node`, so a system filing the same report twice files one node. Each is its own decision.
- Revisit when a second deployment wants per-trait policy, or when traits are copied between enough projects that a declaration across the instance pays for itself.
