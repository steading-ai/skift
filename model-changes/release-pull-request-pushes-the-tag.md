# A release pull request can push the tag

## docs/adrs/011-releases-are-immutable-and-attested.md

```
A person chooses the version and pushes the tag.
Rejected: release-plz or semantic-release choosing the version from commit history.
They automate a decision made a few times a year, and add a bot with write access to do it.
```

A person still chooses the version, by merging the release pull request or by overriding it, but a workflow may now push the tag. Releases ship several times a week, not a few times a year, so the reason for rejecting a tool that reads commit history no longer holds for one that only proposes. [ADR-011](../docs/adrs/011-releases-are-immutable-and-attested.md) decides it.
