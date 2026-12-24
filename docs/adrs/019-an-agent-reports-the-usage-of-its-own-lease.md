---
status: "accepted"
date: 2026-12-23
---

# An agent reports the usage of the lease it holds

## Context and Problem Statement

`ReportUsage` refused every principal but a user, on the ground that the process running an agent counts its tokens and the agent does not. [mill](https://github.com/steading-ai/mill) is that process, and it cannot report when it runs as an `agent` principal. Who may report what an attempt cost?

## Decision Drivers

- Usage is estimate-grade and best effort, and there is no billing ([roadmap](../roadmap.md))
- The policy already permits a lease holder to record usage on its own node, and a check in the handler overrode it
- An orchestrator should not need a user principal, with a person's authority over gates and holds, to report a count

## Considered Options

1. Remove the handler check and let the lease and the policy decide
2. Add an orchestrator principal kind
3. Grant the right to report to named principals

## Decision Outcome

Chosen option: **remove the handler check**, because a report already needs the node's live lease, held by the caller, and the policy already decides who may record usage.

An orchestrator (mill) or a harness (Claude Code, Codex) MAY report actuals. The model doing the work SHOULD NOT: it can estimate, and it does not see its own counts. A principal's kind does not say which of the three is calling, so skift does not enforce this. An easy setup matters more than accurate reporting here, since the provider's billing console is the source of truth and skift's numbers are for review and for building evals.

### Consequences

- **Good**: mill reports as an `agent` principal, with no new kind, table or configuration
- **Good**: Who may report is policy, so refusing agents again is a change to `policy/skift.rego`, which today means building with it
- **Bad**: An agent with access to skift can report a false cost, on a node whose lease it holds
- **Neutral**: A user principal reports as before, and the default policy still refuses a service principal

## Rejected Options

### Add an orchestrator principal kind

- **Good**: An agent doing the work still could not report its own cost.
- **Bad**: A new kind, a migration and policy rules, to protect a number nothing bills on.

### Grant the right to report to named principals

- **Good**: Trust in a reporter would be explicit.
- **Bad**: A table and its administration, for the same number.

## More Information

Revisit if usage becomes metering-grade, or anything enforces a budget from reported actuals.
