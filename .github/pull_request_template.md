## What and why

<!-- What this changes, and why. Link the issue, if there is one. -->

## Checklist

- [ ] The title is `type(scope): Imperative subject`, with `!` after the
      scope for a change a working tool has to act on
- [ ] Tests cover the change (event-sequence assertions preferred)
- [ ] Godoc, and docs/guide.md or docs/reference.md where they cover it, describe
      the new behaviour
- [ ] A change a working tool has to act on has a note in UPGRADING.md
- [ ] A new event kind or field is in JOURNAL.md, and one that changes what
      replay computes raises the schema version
- [ ] `just` and `just build-examples` pass
