# The workflow linter is now called arbitre

## docs/adrs/011-releases-are-immutable-and-attested.md

```
`make lint` runs [jactionlint](https://jactionlint.jdx.dev) over the workflows.
```

This names the linter that `make lint` runs over the workflows. Its v3 is released as arbitre, with its documentation at the new address, so the sentence names arbitre. What the line requires is unchanged: `make lint` lints every workflow. [ADR-011](../docs/adrs/011-releases-are-immutable-and-attested.md) still decides it.
