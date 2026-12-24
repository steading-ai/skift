# An agent reports the usage of the lease it holds

[ADR-019](../docs/adrs/019-an-agent-reports-the-usage-of-its-own-lease.md) decides this. The service refused `ReportUsage` from every principal but a user. It no longer does, so the lease and the policy decide, and the policy already permitted a lease holder to record usage on its own node. The report still needs the node's live lease, held by the caller.

## docs/domain-model.md

```
An agent principal cannot complete a gate, place or release a hold, or report usage, because those are a person's or an orchestrator's to do.
```

The sentence listed usage among what an agent may not do. Gates and holds stay a person's. Usage leaves the list, and the next sentences say on which node an agent may report and that the counts are not checked.

## proto/skift/v1/service.proto

```
It is the orchestrator's call: the process that runs an agent is the one that can count its tokens, and an agent principal is refused.
An agent says what work is expected to cost instead, with the estimate_node operation of a patch.
Reporting what an attempt actually cost is ReportUsage's, and the orchestrator's.
```

These said that only an orchestrator, holding a user principal, could report. An orchestrator running as an `agent` principal had no way to. The comments now say the caller must hold the lease, whatever it is that holds it.
