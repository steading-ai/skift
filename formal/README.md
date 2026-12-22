# Formal models

Models of skift's concurrency that TLC checks exhaustively inside small bounds. Specs check the interleavings someone thought of; a model checks every one. There are three models today:

| Model | What it covers | Agents find it through |
|---|---|---|
| [leases](leases/README.md) | Claiming, renewing, releasing, expiring and fencing a lease on one node | The lease-fencing skill, `.claude/skills/lease-fencing/SKILL.md` |
| [locks](locks/README.md) | The order of node, lease and graph locks across two nodes, and whether any writer can deadlock | The lease-fencing skill, `.claude/skills/lease-fencing/SKILL.md` |
| [watch](watch/README.md) | The change stream cursor: commit order, page size, partial reads and resuming from an old cursor | No skill yet; the model's README names the code it covers |

## Run them

```bash
formal/check.sh                 # every model
formal/check.sh leases          # one
formal/check.sh --drift         # only whether the covered code still matches each model
```

A full run needs `mise`, which installs the Java and TLC that `mise.toml` pins if they are missing, and no database. `KEEP_DIR=<dir>` keeps TLC's output there, a directory per model, which the pstack `/statechart` skill can draw. `--drift` needs neither Java nor TLC.

`make lint` runs `--drift` as hk's `formal` step, and CI's `model` job runs everything. A full run prints one line per check, and every line should read `ok`.

## What a model directory holds

| File | What it is |
|---|---|
| `<Name>.tla` | The model, the only `.tla` in the directory |
| `base.cfg` | TLC configuration every check shares: the specification, symmetry, and the constants that do not vary |
| `checks` | One row per check, with fields separated by `\|`: a name, the expected result (`holds`, or the invariant TLC must report broken), the distinct states a passing run must reach (or `-`), the constants for that run, and the invariants to check |
| `covered` | The code the model describes, one path per line. hk reads it as well |
| `guard` | Optional. Lines of a pathspec and a pattern: a file the pattern matches holds code the model describes, so it must be listed in `covered` |
| `README.md` | What the model stands for, its bounds and what it found, and the `Last in sync` line |

The first row of `checks` is the code as it stands, and it must hold. Every other row changes one thing, usually through a `Variant` constant the model branches on, and must break a rule, which shows that the rules can fail. The state count on the first row catches a change that makes the model pass by exploring almost nothing.

The `Last in sync` line in a model's README names the commit the model was last confirmed at and a digest of the files `covered` lists. The script compares a digest rather than a commit, because a squash merge discards a branch's commits.

## When the covered code changes

`DRIFT` means a covered file changed, moved or went away since the model was last confirmed, or that the guard found code outside `covered`. The model does not read the Go or SQL, so until you do these steps its `ok` lines describe the old code.

1. Read the diff against the table in the model's README that maps each action to code. If no action's behavior changed, go to step 4. If the code moved, update `covered`.
2. Change the matching action in the `.tla` to do what the code now does, even if you suspect it is wrong. If you removed or reordered a guard, see whether a variant already describes it.
3. Run the model. If the first check fails, read the steps TLC prints, then replay them against PostgreSQL as a spec, as `internal/domain/lock_order_test.go` does with `pauser` and `tracedStore`. If the replay reproduces it, it is a bug: fix the code and keep the spec. If not, the model is wrong: fix the action. Never weaken a rule to get a pass. If only the state count changed, read why before you record the new one.
4. Once the model describes the code, put the digest that `DRIFT` printed in the README's `Last in sync` line, with the commit it was confirmed at. Never update it only to silence the script.

## Add a model

Make a directory with the files above, and add a row to the table at the top. If a skill should send agents to it, give the skill a description that names the code it covers, and keep the model's detail here rather than in the skill. If the model's covered code lives outside what hk already globs for the `formal` step in `hk.pkl`, add it there.
