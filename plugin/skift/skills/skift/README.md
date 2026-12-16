# `skift` — Driving the Work Graph

Teaches an agent to take, do and finish work in a skift graph, through the tools of the skift MCP server or the `skift` CLI. A harness loads it whenever a conversation touches a graph, and it can be asked for by name:

```text
use the skift skill to claim the next node and work it
use the skift skill to decompose this into nodes an agent can pick up cold
```

## Why this exists

Skift's surface reads like a search engine and is not one. An agent that arrives wanting work reaches for the verbs it knows — list, search, pick the most promising node, take that one — and every step of that instinct is wrong here:

- **`claim` names no node.** It *is* the selector. Neither the CLI nor the MCP tool accepts the node you picked out of a listing, so searching first produces a choice you cannot act on. The service has a `Claim` RPC that takes a named node, for orchestrators that were told which node to run; these surfaces leave it out so that looking for work stays one call.
- **`claim` already returns the body.** A `show_node` before it fetches a summary of what the claim was about to hand over whole.
- **A listing is stale as it prints.** Claims lock `SKIP LOCKED`, so the node an agent is reading about is the node a concurrent claimant just took.
- **The ready set contains gates.** A claim that does not filter by `assignee_kind` can land on work filed for a person rather than an agent.

So the body opens on `claim` → `inputs` → work → `complete`, says plainly that nothing precedes the claim, and demotes reading the graph to what it is genuinely good for: explaining an empty answer, triage, and reporting.

The second failure is quieter. Three relations in the model all read as "depends on" — an edge, a parent, a hold — and choosing wrong builds a graph that is valid, silent, and not the one anyone meant. `Traps` is that list, kept short enough to survive in a context window.

## Files

| File | Holds |
|---|---|
| `SKILL.md` | the loop, the model, the traps — what an agent needs in context |
| `references/commands.md` | every command, the patch operations, settings, identity |
| `references/work-orders.md` | what a node body owes an agent starting cold |

Installing the skill and registering the MCP server are in [Agent skills and the MCP server](../../../../docs/agent-skills.md). The Claude Code plugin and its version-as-cache-key gotcha are in [the plugin README](../../README.md).
