# Entries and traits

ADR-019 adds entries on nodes and traits declared on a project. Each line below is extended rather than changed in meaning: what it said still holds, and it now also names what the ADR adds.

### docs/domain-model.md

```
It also carries one annotation that is none of the four: the URL of the repository the project delivers to, stored for the orchestrators that work the graph so that two of them and a person agree on where the code lives.
```

A project still is exactly the four things this paragraph names, and the repository URL is still an annotation skift never reads. Traits are a second annotation of the same kind: a project's declaration of what its namespaces of entries mean, which skift uses only to check an entry's shape and never to decide readiness, rollups or lifecycle. [ADR-019](../docs/adrs/019-entries-and-traits.md) decides it.

### policy/skift.rego

```
principal {id, kind} kind is user, agent, or service action one of the action names below resource {node, edge, lease, comment} what the action is applied to, as it stands before; a search or an inputs read carries the node it would show after {node, edge, comment, usage} the proposed post-state; absent for actions that remove lease {id, node_id, holder} the lease the request carries
```

The input document still has the same five fields with the same meanings. `resource` and `after` each gain an `entry`, the entry as it stands before a `set_entry` or `remove_entry` and as it would stand after, so the policy can let an agent change only the entries it wrote. An entry's value is never part of the input. [ADR-019](../docs/adrs/019-entries-and-traits.md) decides who may write an entry.

### proto/skift/v1/service.proto

```
VIEW_SUMMARY is VIEW_REFS plus what choosing work needs: id, project_id, title, kind, priority, assignee_kind, assignee, labels, and human_touched.
```

The summary view still carries what choosing work needs and never the body. It gains `entry_counts`, how many entries a node holds in each namespace, so a reader sees that votes or plan fields exist, and how many, without paging the entries themselves. `Ready` neither filters nor sorts by them. [ADR-019](../docs/adrs/019-entries-and-traits.md) decides it.
