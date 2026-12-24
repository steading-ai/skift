# Agents cannot route around a gate

Two routes let a non-user principal get past a person's gate. It could unlink, and in some cases drop or reclassify, a gate somebody else filed ([#262](https://github.com/steading-ai/skift/issues/262)), and a lease holder could complete a node its own open gate still blocked ([#240](https://github.com/steading-ai/skift/issues/240)).

[ADR-009](../docs/adrs/009-the-default-gate-policy-is-notification.md) already decides both: an agent principal "cannot complete, claim, reclassify, or unlink any gate, whether or not it filed it", and the gate is what a person must do before the work moves on. The veto table and the policy implemented a narrower rule than that sentence, scoped to the filer.

## The ADR

The table's three filer rows now cover every gate. The completion half of the first row is dropped from it, since the row above already refuses every non-user principal on any gate. The sentence under the table gains `drop`, which the table always covered for the filer and now covers for any gate. Somebody who wants two-person approval writes rules scoped to the filer, because the shipped rules no longer mention the filer at all.

```
The filer may not complete or drop its gate
non-user principals only
The filer may not change its gate's `assignee`, `assignee_kind`, or `kind`
non-user principals only.
The filer may not unlink its gate
An agent principal cannot complete, claim, reclassify, or unlink any gate, whether or not it filed it.
An organization wanting approval separated between two humans re-adds the unscoped filer rules in its own Rego, which is what embedded policy is for.
```

## The domain model

The Gates section and the agent's policy summary described the filer rule. They now describe the rule over any gate, per ADR-009. The scoping to non-user principals is unchanged: a user still disposes of any gate.

```
**An agent cannot dispose of the gate it filed.** Policy forbids a non-user principal that filed a gate from dropping, completing, reassigning, reclassifying, or unlinking it.
**A user disposes of its own gates.** The filer rules are scoped to non-user principals.
An organization wanting approval separated between two humans re-adds the unscoped filer rules in its own Rego.
May not dispose of a gate it filed.
```

## The default policy

The drop, update and unlink vetoes match `gate` where they matched `filed_gate`, so their refusals no longer say "the principal that filed" the gate. The completion veto for the filer is removed: the veto above it already refuses every non-user completion of any gate, so it only added a second reason to the same refusal. With it go `verb` and `filed_gate`, which nothing else used.

```
An agent that filed one may not dispose of it, reclassify it, or unlink it, because each of those routes around the person the gate asks, and the last two do it silently.
An organization wanting approval separated between two humans re-adds these rules unscoped in its own Rego.
input.action in {"drop_node", "complete_node"}
filed_gate(input.resource.node)
msg := sprintf("the principal that filed gate %s may not %s it: a person decides it; comment what you found on it and release your lease with reason gate", [input.resource.node.id, verb[input.action]])
msg := sprintf("the principal that filed gate %s may not change its %s: that would take the gate away from the person it asks; comment what you need on it and release your lease with reason gate", [input.resource.node.id, field])
filed_gate(end)
msg := sprintf("the principal that filed gate %s may not unlink it: your work waits on it until a person completes it; comment what you need on it and release your lease with reason gate", [end.id])
verb := {"drop_node": "drop", "complete_node": "complete"}
filed_gate(node) if {
gate(node)
node.created_by == input.principal.id
```

## Unblocking filed work

An agent may still unblock work it filed, except from a gate. These two lines gave the permission without the exception, which the unlink veto now applies to every gate and ADR-009 already stated. The exception covers a finished gate too: the edge is the record of what the work waited on, and a reopened gate has to block it again.

```
It may also block what it filed on anything it can see in the project, and unblock it again.
Holding no lease, an agent may block a node it filed on anything it can see in the project, and unblock it again: only work it filed itself waits differently as a result.
```

## Both ends of an edge

The unlink veto covers an edge into a gate as well as one out of it, so an agent cannot re-plan a gate's prerequisites either. Removing one asks the person sooner than planned, about something that may not be ready. ADR-009 says an agent cannot unlink any gate, and the veto on filed gates already covered both ends.

## Completion, which only adds a line

`complete_node` is now refused while a `blocks` edge into the node is unsatisfied, for every principal. It is a rule of the graph rather than of the default policy, because the model already says a gate "is satisfied only by completion" and a `blocks` edge is what keeps a node from being ready. The domain model's Completion section says so.

The rule is not scoped to agents. A user can always complete the blocker, or remove the edge, so no user is deadlocked by it.

## For the release notes

Completing a node is now refused while a blocker or gate on it is unsatisfied. mill needs its denial fix before a release carrying this: it reads a failed precondition containing "lease" as a lost lease, and the refusal a lease holder gets for an open gate says to release its lease.
