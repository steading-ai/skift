# Entries and traits

ADR-019 adds entries on nodes and traits declared on a project. Each line below is extended rather than changed in meaning: what it said still holds, and it now also names what the ADR adds.

### docs/domain-model.md

```
It also carries one annotation that is none of the four: the URL of the repository the project delivers to, stored for the orchestrators that work the graph so that two of them and a person agree on where the code lives.
```

A project still is exactly the four things this paragraph names, and the repository URL is still an annotation skift never reads. Traits are a second annotation of the same kind: a project's declaration of what its namespaces of entries mean, which skift uses only to check an entry's shape and never to decide readiness, rollups or lifecycle. [ADR-019](../docs/adrs/019-entries-and-traits.md) decides it.
