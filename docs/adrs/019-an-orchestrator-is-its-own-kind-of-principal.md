---
status: accepted
date: 2026-12-16
---

# An orchestrator is its own kind of principal

## Context and Problem Statement

Skift has three kinds of principal: `user`, `agent` and `service`. An orchestrator fits none of them. [mill](https://github.com/steading-ai/mill) runs as a `user` today, because `ReportUsage` refuses everyone else. Skift then treats it as a person, so no gate veto applies to it or to the models it runs. mill's own requirements say it must never run as the operator (R-35).

What principal should an orchestrator in its own trust zone have, so that it can report what an attempt cost and still can't answer a gate?

## Decision Drivers

- A gate must hold against an unattended worker ([ADR-009](009-the-default-gate-policy-is-notification.md))
- Cost is counted by the process that runs the agent, never by the agent's account of itself
- Identity comes from the transport, and the trust zone is the delegation ([ADR-006](006-provenance-not-authority.md))
- A reader of the event log should be able to tell an orchestrator from an agent and from a person

## Considered Options

1. An `orchestrator` kind
2. Let `agent` principals report usage on a lease they hold
3. Stored delegation grants
4. Keep orchestrators on `user` principals

## Decision Outcome

Chosen option: **an `orchestrator` kind**, because it names what is already there. `onlyOrchestrators` passes users only because no kind says "orchestrator".

| Action | `agent` | `orchestrator` | `user` |
|---|---|---|---|
| Claim, complete and change work under its own lease | yes | yes | yes |
| File nodes and gates; comment on and estimate work under its own lease | yes | yes | yes |
| Report usage on a lease it holds | no | **yes** | yes |
| Claim or complete a gate | no | no | yes |
| Drop, reclassify or unlink a gate it filed | no | no | yes |
| Place or release a hold | no | no | yes |

- The default policy gives an orchestrator every rule an agent has, and the gate vetoes apply to both.
- `ReportUsage` admits `user` and `orchestrator`. The lease check stays as it is.
- `skift admin bootstrap --kind orchestrator` creates one.
- An orchestrator's writes don't count as `human_touched`.

An orchestrator that wants to park failed work files a gate that blocks the node. The node leaves the ready set, and the person who answers the gate puts it back. This needs no new permission.

### What this changes in the contract

The proto defined `PRINCIPAL_KIND_AGENT` as "a model-driven agent or the orchestrator running one". This decision takes the second half away: an orchestrator has a kind of its own, and `agent` means the model-driven agent. No principal that already exists changes kind, so an orchestrator bootstrapped as `agent` stays one and still can't report usage.

### Consequences

- **Good**: mill can leave the operator's account, and it can then no longer answer a gate.
- **Good**: The rule that agents don't report their own cost keeps its meaning.
- **Good**: "Who did this?" has an answer in the event log without joining on `harness`.
- **Bad**: A fourth kind touches the proto enum, three database constraints and the default policy. An organization with its own policy has to add the kind before an orchestrator can do anything.
- **Neutral**: The kind is only as good as the trust zone. A model that runs under the orchestrator's uid is that orchestrator, so it could report a false cost. Keeping the two apart is the deployment's job.

## Rejected Options

### Let `agent` principals report usage

- **Good**: The smallest change. The default policy already allows it, and only the check in front of the RPC refuses.
- **Bad**: Every agent could then report its own cost, which the current design rules out on purpose.

### Stored delegation grants

- **Good**: The event would name both the orchestrator and the person it acts for.
- **Bad**: A table, an RPC, a lifecycle and a second authorization path. It also hands over a person's authority, which is what this deployment is trying to avoid.

### Keep orchestrators on `user` principals

- **Good**: Nothing to build.
- **Bad**: Gates stop nothing. mill promises not to answer them, but that promise lives in mill's code, next to the model.

## More Information

Follows [ADR-006](006-provenance-not-authority.md) and [ADR-009](009-the-default-gate-policy-is-notification.md). Raised in [#204](https://github.com/steading-ai/skift/issues/204).

Revisit if an orchestrator needs to act for a particular person, which is the case for delegation grants, or if a second kind of worker needs a permission of its own. That would be a sign that kinds should become roles.
