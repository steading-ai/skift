# AGENTS.md

## What this repo is

Skift is an agent-first project management system built on directed acyclic graphs. A project is a graph of work; when a node's dependencies are satisfied it is ready, and ready work can be claimed and run in parallel. Skift stores the plan. It does not orchestrate, sandbox, or supervise.

- **Design is frontloaded and authoritative.** `docs/` settles the decisions; code follows it, not the other way round.
- **The backlog lives in skift.** The work on this repository is a graph in a running skift service, and each node is a work order.
- **Success is what the roadmap's milestones name.** `docs/roadmap.md` defines each by what becomes possible, not by a date.

## If you are working a node

A node's body is the work order, and the result of every done node that blocks it is its input. Read them, and more of the graph when you need it, with `skift`:

```bash
skift node show '#18'   # the node in full
skift inputs '#18'      # what its finished predecessors handed over
skift explain '#18'     # why something is not ready
```

The work order names the documents that govern it. Read them before writing code; they are the authority when they disagree with existing code.

Your contract is the node's **Acceptance criteria** and **Scenarios**. Every criterion must hold, and every Gherkin scenario must exist as an executable Ginkgo spec whose assertions match its Then clauses.

## Repo map

```
cmd/skift/       binary entrypoint; one binary, three faces (CLI, MCP server, service)
internal/        application code; only internal/domain and internal/admin may import internal/store, and only internal/store reaches PostgreSQL
proto/, gen/     the wire contract and its generated Go. The proto is the domain model
policy/          the default authorization bundle, in Rego, with its own spec suite
docs/            the design, which is authoritative, and the guides
  adrs/          decisions and their rationale
model-changes/   one file per change that removes, rewords or extends a line of the contract, saying why; the `model-change` step in `make lint` requires it
plugin/          the skift Claude Code plugin: the skills agents read, and the MCP server
.claude-plugin/  the marketplace manifest that offers the plugin from the repository root
packaging/       the rpm and the image: nfpm configuration, scriptlets, and the Containerfile
contrib/         what a deployment copies: the compose file, its settings template, and the systemd units
tests/acceptance end-to-end scenarios against the built binary and a real database
compose.yaml     PostgreSQL for local development
archive/         retired machinery and dated records. Unmaintained, not authoritative
```

## How to work here

Canonical commands live in `Makefile`; tool versions in `mise.toml`. Only podman is assumed to be installed.

```bash
mise install            # bootstrap every tool
make build              # ./skift
make test               # all specs
make test-unit          # specs needing no database
make test-db            # specs needing PostgreSQL, via testcontainers
make test-acceptance    # the end-to-end scenarios
make cover              # statement coverage of hand-written code, gated by coverage.baseline
make test-race          # all specs under the race detector
make fuzz               # the fuzz targets in *_fuzz_test.go, FUZZ_TIME each
make mutate             # mutation testing over PKG (internal/domain by default); slow, read the survivors. DIFF=main for changed lines only
make mutate-store       # the same over internal/store, each mutant judged by every suite but the root specs and the acceptance scenarios
make mutate-sql         # breaks each rule of the store's SQL in turn (internal/tools/mutatesql/mutants.go); every mutant must be killed
make lint               # hk check --all: each step in hk.pkl in parallel (golangci-lint, go vet, buf, jactionlint, rumdl over Markdown, squawk and the floor policy over new migrations, the model-change check over the contract, opa, goreleaser, generated code, the digests of the formal models); hk fix applies their fixes
make release            # what a release uploads: archives, SBOMs and checksums, in dist/release/
make generate           # buf and sqlc codegen; commit the output
make db-up              # local PostgreSQL for interactive work
```

Before you finish, this must pass:

```bash
make lint && make test
```

In Claude Code, `.claude/settings.json` runs `hk agent stop-hook` when an agent ends its turn: hk's checks over the files that differ from `HEAD` must pass, or the turn goes on with the failure. A turn that ends in a commit checks nothing. To turn it off for yourself, set Claude Code's `disableAllHooks` in `.claude/settings.local.json`. `HK_SKIP_HOOK=check` also silences it, but it turns `make lint` into a no-op too.

Specs are Ginkgo and Gomega. Two lint rules carry design decisions rather than style. `depguard` stops anything but `internal/domain` and `internal/admin` importing `internal/store`, and anything but `internal/store` importing pgx, so only the store reaches PostgreSQL. `forbidigo` keeps `testing` out of everything but `*_suite_test.go`, and `store.Raw` and `Store.Pool` out of everything but specs. If either fires, the fix is the code, not the config.

## Change hygiene

- Do the node you were given. If a dependency is missing, report it rather than building it.
- Add specs with the code. A criterion with no spec is not done.
- Follow the patterns already in the tree over your own preferences.
- No repo-wide reformatting, and no dependency the work order did not name.
- Never commit a secret. `.env` is ignored; `.env.example` is the template.
- Changing how a lease is claimed, renewed, released, expired or fenced means using the lease-fencing skill, `.claude/skills/lease-fencing/SKILL.md`, in the same change: it runs the models in `formal/leases` and `formal/locks`. `make lint` fails until the model is confirmed against the new code.
- Changing how the change stream reads or hands out a cursor (`internal/domain/watch.go`, the event queries, `tx_id`) means running `formal/check.sh watch` and following "When the covered code changes" in `formal/README.md`: `make lint` fails until `formal/watch` is confirmed against the new code.
- A change that removes, rewords or extends a line of the contract (the proto, `docs/domain-model.md`, `docs/core-principles.md`, `docs/adrs/`, `policy/*.rego`, the migrations and the queries) cannot pass `make lint` until a `model-changes/<slug>.md` in the same change quotes each such line and says why, and which ADR decides it. `docs/developing.md` has the steps.
- Generated code is committed. Run `make generate` and include the result.
- A migration never introduces a required stop. It applies in one run from every released schema; work that cannot becomes a migration that can, or a background job the new binary carries. A migration that removes or changes something raises the schema's compatibility floor, and only to a release that has been on `stable` for seven days, which the `floor-policy` step in `make lint` checks. The floor is the lowest migration version a binary must carry to serve the schema; the migration raises it with one statement, `UPDATE schema_floor SET version = N;`, where N is the newest migration that release carries, and its down sets back the floor it found. A migration that only adds leaves the floor alone, and never adds a `NOT NULL` column without a default, which would fail an older release's inserts. The downgrade spec runs every release at or above the floor against the current schema, so a migration that leaves the floor alone but breaks one of them fails `make test`. `docs/adrs/015-upgrades-and-migrations.md` and `docs/adrs/018-unattended-upgrades.md` have the rules and what enforces them.

## Before you merge

What a pull request needs depends on what it touches.

- It touches no contract surface: a review and green CI.
- It only adds to the contract: also name the one fact that makes it safe, and prove it by running code.
- It removes, rewords or extends a contract line, or has a migration: also a review by someone or something that did not write it and that reads the diff against `docs/` rather than against the PR's own account, and tell the other maintainer before merging. That is a heads-up, not a wait for approval.

The `model-change` check sees text, not meaning. A change made only in Go that alters what a lease, readiness, a hold or a permission means takes the last rule too, though the check stays quiet.

## Where to look first

- **What skift is and is not** — `docs/vision.md`, then `docs/core-principles.md`. The principles have teeth; violating one should feel wrong.
- **The model you are implementing** — `docs/domain-model.md`. Nodes, edges, readiness, holds, leases, patches, events. This is the single most useful file in the repo.
- **How the pieces fit** — `docs/architecture.md` for the request path, transports, and trust boundaries.
- **Data people and systems keep on nodes** — `docs/traits.md` for entries and traits, `docs/traits-examples.md` for them in use.
- **Why something is the way it is** — `docs/adrs/`. Check here before changing a decision.
- **What is planned and deliberately deferred** — `docs/roadmap.md`.
- **How to build it, run a development database and run the specs** — `docs/developing.md`.
- **How it is installed** — `docs/install.md` for a server in containers, the CLI and an agent; `docs/deploying.md` for the rpm under systemd; `docs/agent-skills.md` for the skills and the MCP server.
- **How it is checked and released** — `docs/ci.md` for the workflows, `docs/releasing.md` to cut a release, `docs/verifying-a-release.md` to check one.
- **How skift fits into Steading, and how the project is run** — the Steading wiki: [skift](https://github.com/steading-ai/wiki/blob/main/pages/skift.md), [contributing](https://github.com/steading-ai/wiki/blob/main/pages/contributing.md), and [governance](https://github.com/steading-ai/wiki/blob/main/pages/governance.md). It is the authority on what Steading and its components are, and on contributing, governance, and licensing; this repository's `docs/` is the authority on skift itself.
- **What used to be here** — `archive/README.md`. The loop that built the first version, the first backlog, and dated plans and notes. Records, not guidance.
