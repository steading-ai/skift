# An orchestrator is its own kind of principal

[ADR-019](../docs/adrs/019-an-orchestrator-is-its-own-kind-of-principal.md) decides every line below. It adds a fourth kind of principal, `orchestrator`, so a process that runs agents can report what an attempt cost without being treated as a person.

## proto/skift/v1/skift.proto

```
PRINCIPAL_KIND_AGENT is a model-driven agent or the orchestrator running one.
```

This said an orchestrator was a kind of `agent`. It no longer is. The orchestrator has its own value, `PRINCIPAL_KIND_ORCHESTRATOR`, and `agent` now means only the model-driven agent. This is the one line here that narrows a definition and does more than add a name to a list. No existing principal changes kind, so an orchestrator already bootstrapped as `agent` stays one and still cannot report usage.

```
// PrincipalKind classifies who acts: a person, an agent, or a service.
```

The list of kinds, which gains the orchestrator.

```
// ASSIGNEE_KIND_AGENT restricts completion to agent principals.
```

This reads as though only an agent could complete such a node. An orchestrator can too, and a user always could. The line now says who the work is for and that a user may complete it. `ASSIGNEE_KIND_USER` still makes a gate that only a person passes.

```
// Principal is an actor: a person, an agent, or a service.
// Output only. Whether the principal is a user, an agent, or a service.
```

The same list of kinds on the `Principal` message.

## docs/core-principles.md

```
A principal is a user, an agent, or a service.
```

The list of kinds again. The principle it sits under is unchanged: all of them use one API, and policy is what differs.

## docs/domain-model.md

```
`agent` or `user`, matching `Principal.kind`.
```

`assignee_kind` no longer matches `Principal.kind` one to one, because there is no `orchestrator` assignee. An `agent` node is work for either.

```
`user`, `agent`, `service`.
`skift admin bootstrap --kind` creates the first two; a principal's kind never changes
Bootstrap refuses a uid held by a principal of the other kind, so a person is never turned into an agent or the reverse, and a new organization's first principal is always a user.
```

There are four kinds and `bootstrap` creates three, so "the first two" and "the other kind" are now wrong. That a kind never changes, and that the first principal is a user, both stand.

```
An agent principal cannot complete a gate, place or release a hold, or report usage, because those are a person's or an orchestrator's to do.
```

Every refusal stands. The line now also says an agent cannot claim a gate, which the policy already refused. "An orchestrator's to do" is true only of reporting usage, and the paragraph after it says so.

```
The default Rego policy for an agent:
Parking work is a user's call; an agent that thinks work should be parked says so in a comment.
```

The default policy now covers the orchestrator too. An orchestrator parks work by filing a gate that blocks it, which needs no new permission.

## policy/skift.rego

```
principal {id, kind} kind is user, agent, or service action one of the action names below resource {node, edge, lease, comment} what the action is applied to, as it stands before; a search or an inputs read carries the node it would show after {node, edge, comment, usage} the proposed post-state; absent for actions that remove lease {id, node_id, holder} the lease the request carries
```

The input's documentation. Only the list of kinds changes.

```
input.principal.kind == "agent"
```

Every rule and veto that asked for an `agent` now asks for a `worker`, which is an agent or an orchestrator. An agent is allowed and refused exactly what it was before. The orchestrator gets the same, vetoes included, so it is refused wherever an agent is.

```
A project is an authorization scope, not a unit that requires a grant, and it is free to create: a user or an agent opens one without ceremony.
An agent may create a node at the root of a project, or under a lineage it created itself, holding no lease at all: that is how an agent turns intent into a graph.
Holding no lease, an agent may block a node it filed on anything it can see in the project, and unblock it again: only work it filed itself waits differently as a result.
A gate is a person's to perform, so it is not an agent's to take.
A claimed gate leaves the ready set and its lease renews itself, so an agent holding one hides it from the person it is waiting for.
msg := sprintf("an agent may not claim gate %s: a person performs it; do the preparation in a node of your own that the gate depends on, and leave the gate ready for a person", [input.resource.node.id])
# The default policy grants an agent write and link on its own nodes only.
```

The same rules, restated for a worker. The refusal message changes its subject so an orchestrator is not told it is an agent. A policy of your own that matches on `agent` has to add `orchestrator` before an orchestrator can do anything, which ADR-019 lists as a cost.
