# Stability

pipeline is at v0: a minor release can change the API, and
[UPGRADING.md](../UPGRADING.md) says what to do about each change that a
working tool can see. The journal is promised already, as an operation can
outlive the build that started it.

## The API

A patch release changes no API. A minor release that removes or renames
something gives its replacement in UPGRADING.md. Any release can:

- **add values to an enumeration**, such as `EventKind`, `Outcome`, `Reason`,
  `Status`, `ItemStatus`, `ErrorKind`, `Situation` or `RollbackVerdict`. Give
  every `switch` over one a `default`;
- **add fields to a struct.** Use keyed struct literals. Comparing structs
  with `==`, or using them as map keys, is covered only where a type's
  documentation says so: a new field can be a slice;
- **raise a limit**, a `Max…` constant;
- **change text meant for people**: error messages, `cli.Describe`,
  `cli.DescribeState`, and what the plain, slog and terminal
  observers write. Match errors with `errors.Is` and `errors.As`, read
  `State` and `State.Next` rather than parsing that text, and treat golden
  files of it as yours to update. `pipelinetest.Trace` is the exception: its
  lines, `kind path [outcome[/reason]]`, are made of the journal's own words,
  and keep their form.

No interface you implement, such as `Step`, `Observer` or `Approver`, gains a
method: a new capability comes as an optional interface, as `Checker` and
`Flusher` did.

New behaviour comes by composition where it can: a step wrapped with
`WrapWith`, code in the step itself, or a [recipe](./recipes.md) built from
those. The core grows only for what needs the journal's rules, such as what
counts as done, which a tool built on it can't reach.

## The journal

[JOURNAL.md](../JOURNAL.md) is part of the API.

- **Every event carries the schema version it was written as**: 4, for every
  release since v0.12.0.
- **A release refuses a newer version** with `ErrJournalTooNew`, and changes
  nothing in the journal. UPGRADING.md says which release raises the version:
  upgrade whatever else reads the journal, such as a status command, before
  the tool that writes it.
- **A new event kind, field or value comes without a new version** only if a
  reader that treats it as JOURNAL.md says, ignoring kinds and fields it
  doesn't know, still gets every element's state right.
- **A release reads every journal written by v0.11.0 or later** in versions
  it knows, and resumes and rolls one back as the release that wrote it would
  have, unless UPGRADING.md says otherwise.
- **`Approve` and `RequestStop` work with a run of another release**, as long
  as they can read its journal's version.

## Go and platforms

pipeline needs the Go that its `go.mod` names, Go 1.26 today, and CI tests
with that version. A minor release can raise it, but not past the older of
the two releases the Go project supports at the time. File journals need
Linux, macOS or a BSD. Elsewhere, Windows included, the packages build, and
`OpenJournal` and `OpenExistingJournal` return an error matching
`errors.ErrUnsupported`.

## The terminal module

`observers/terminal` is a module of its own, to keep its dependencies out of
the core, but it shares the core's version. The release workflow tags both
together, and `observers/terminal` vX.Y.Z requires core vX.Y.Z, which
`go get` brings with it: use the same version of both. Between releases,
main's `observers/terminal/go.mod` requires a commit of the core on main, so
the terminal view keeps up with what the core adds in the same release; only
the tags matter to a tool. The terminal's output, and the versions of its own
dependencies, can change in a minor release.
