# Entries and traits

Skift's graph says what work exists, what it depends on, and who holds it. People and the systems around skift also want to keep their own data on a node: votes on a report, a deadline on an initiative, the issue an error tracker filed a bug from. Entries hold that data, and traits say what it means.

## Entries

An entry is a JSON value on a node, under a namespace and a key:

```text
friction#1   stead.ing/votes   session-a   true
platform#2   stead.ing/plan    deadline    "2027-03-01"
```

The namespace says whose convention the entry follows, written as a domain and a name after Kubernetes annotation keys: `stead.ing/votes` is Steading's, and `errors.example.com/issue` would be an error tracker's. The key is the namespace's to define, and the value is any JSON but null, up to 16 KiB.

Setting an entry adds it or replaces its value. Setting the value already stored changes nothing and records nothing, and removing an entry is recorded like any other change. A node's summary and full views carry how many entries it holds in each namespace, so a count is one read, and the entries themselves are listed by their own command.

A vote shows why entries are keyed rather than counted. Each voter sets its own key, so two votes never conflict, a voter voting twice is still one vote, and the tally is the number of keys. There is no counter to drift.

## Traits

A trait is a project's declaration of one namespace: a summary of one line, an optional guide in Markdown, and an optional [JSON Schema](https://json-schema.org/understanding-json-schema/). A project declares its traits as a list, and declaring a new list replaces the old one.

When a trait has a schema, every entry set in its namespace on the project's nodes must match it. The schema sees the key and the value together, as `{"key": …, "value": …}`, so one schema can allow only certain keys and give each its own type. An entry that doesn't match is refused, and the refusal names the trait, the key, and what failed. A namespace with no trait, or a trait with no schema, takes any value. Changing a trait never rechecks the entries already stored; the next write to each is checked against the schema then in force.

A trait reaches the people and agents who use the project. `skift project show` lists each trait, and an MCP session names the traits of its current project in its instructions, with a pointer to the guide.

## What skift does and does not do with them

Skift stores entries, records who wrote each one and when, and checks them against a trait's schema. It never reads what they mean:

- **Ready ignores them.** It neither filters nor sorts by an entry, so a deadline changes nothing about what an agent claims next. Ready stays dumb, and a consumer that wants to sort by deadline or by votes computes the order itself.
- **They are not a workflow.** A namespace can hold `{"stage": "review"}` and skift can't stop it, but nothing acts on it. Flow control is holds, gates and edges: a review is a node, and a person's sign-off is a gate.
- **Search and rollups leave them out.** Search covers titles, bodies, results and comments, and nothing totals an entry across nodes.
- **Writing one needs no lease.** An entry changes neither its node nor its readiness, so it isn't fenced, and a held node takes entries as it takes comments.

## Who may write what

| Who | May |
|---|---|
| A user | Set or remove any entry, and declare a project's traits |
| An agent | Add a key that does not exist yet, on any node, and change or remove only the entries it wrote |
| A schema | Refuse any entry in its namespace, whoever writes it |

An entry is attributed to the principal the transport resolved, never one a client claims, so a consumer weighing a vote or a deadline knows whether a person or an agent set it. Only a user may declare traits, because a guide reaches agents as instructions from whoever runs the deployment.

Entries and their events are kept forever. What an entry holds is its writer's responsibility: a voter's key is an opaque id, never an email address, and a trait's schema can refuse one.

## Where to go next

- [Trait examples](traits-examples.md) walks through a friction inbox, planning fields and a system filing reports, with the commands.
- `skift entry --help` and `skift project update --help` cover the commands. In an MCP session the tools are `entry_set`, `entry_remove`, `entry_list` and `project_show`, and `apply_patch` takes `set_entry` and `remove_entry` alongside any other operation.
- The [domain model](domain-model.md#entries) defines entries and traits field by field, and [ADR-019](adrs/019-entries-and-traits.md) records why they take this shape.
