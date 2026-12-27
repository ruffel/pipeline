# Contributing

## Setup

Requires Go 1.26+, [just](https://github.com/casey/just), and
[golangci-lint](https://golangci-lint.run) v2.15.0, the version CI uses: older
versions reject the config.

The repo is a Go workspace: the core module at the root, `observers/terminal`
as a module of its own, and the examples together as a third.

## Where things are

| Path                 | What it is                                                         |
| -------------------- | ------------------------------------------------------------------ |
| `*.go` at the root   | The core package, `pipeline`                                       |
| `pipelinetest/`      | Helpers for testing steps and plans, in the core module            |
| `internal/`          | Code the core and `pipelinetest` share, not part of the API        |
| `observers/terminal` | The styled terminal view, a module of its own                      |
| `examples/`          | Programs people copy, a module of their own, linted like the core  |
| `testdata/`          | Journals written by earlier releases, which the tests read back    |

The documentation has these parts, each with its own job:

- **README.md** says what pipeline is, and gets a newcomer running with two
  quickstarts. Keep it short: what else there is to say goes in the others.
- **docs/guide.md** teaches: a tutorial, then a tour of the features.
- **docs/recipes.md** has steps and wrappers to copy.
- **docs/reference.md** has the rules in full, and **docs/model.md** has them
  as tables.
- **docs/stability.md** says what a release may change.
- **DESIGN.md** says why it works the way it does, and what it leaves out.
- **JOURNAL.md** documents the event format for readers outside Go.
  `journal_doc_test.go` fails if it misses an event kind or field.
- **UPGRADING.md** says what each release changes for a tool built on the
  one before. Notes for v0.11.0 and earlier are in
  docs/upgrading-archive.md.

## Workflow

```bash
just                       # test and lint the core and observers/terminal
just build-examples        # build the examples and run their tests
just check-clean           # fmt + tidy must leave no diff (enforced in CI)
just vet-windows           # compile for Windows: the package must build there
just vet-windows-examples  # compile the examples for Windows too
just build-standalone      # build observers/terminal against the core it requires
just example 1             # run an example by its number
```

## Changing behaviour

- **Say it where people read it.** Update the godoc, and docs/guide.md or
  docs/reference.md where they cover the behaviour. Godoc says what a thing
  does and when to use it. The reasoning, and the rules for rare cases, go in
  docs/reference.md.
- **Keep to two running cases** in examples: deploying a service, and
  importing data. A recipe about something else may use its own words.
- **Note what a tool has to act on.** A change that a working tool has to
  act on, such as a run that now fails where it passed, gets a note in
  UPGRADING.md under the release it ships in.
- **Keep the journal readable.** Every release reads journals written by
  v0.11.0 and every one since; `testdata/v0.11.0` has some, and the program
  that wrote them. A new event kind or field that only informs viewers
  keeps the schema version. One that changes what replay computes needs a
  new one, so that older programs refuse the journal instead of misreading
  it: see `SchemaVersion`. Either way, add it to JOURNAL.md.
- **Keep the examples working.** They are what people copy, so CI lints them
  with the same rules as the core.
- **Change a document's code and its compiled copy together.** Every Go
  block in README.md and docs/ is compiled from `examples/internal/readme`,
  and `doc_code_test.go` fails when a block is not found there as written.

### observers/terminal and a core change

On `main`, `observers/terminal` requires a version of the core by number,
and CI builds it that way (`just build-standalone`). The submodule's own
tag requires the core it is released with, whatever main names (see
[RELEASING.md](./RELEASING.md)), so main need not wait for a release: to
use a core change in the same cycle, land the core change first, then point
the submodule at that commit on `main` with `just sync-submodules`, or at
a released core with `just terminal-require vX.Y.Z`.

## Pull requests

- Keep PRs small and focused.
- Use conventional commit titles: `type(scope): Imperative subject`
  (e.g. `fix(core): Strip context cancellation during event emission`).
  - Types in use: `feat`, `fix`, `docs`, `test`, `refactor`, `build`,
    `chore`.
  - Scopes in use: `core`, `terminal`, `examples`, `ci`, `deps`, `release`,
    or none for a change across the repo.
  - Add `!` after the scope, as in `fix(core)!:`, for a change a working
    tool has to act on, such as a fix that changes what a tool sees. It
    needs a note in UPGRADING.md.
    The API Compatibility check lists what a pull request changes in each
    module's exported API in its job summary. At v0 it only reports. Once
    the latest release is v1 or later an incompatible change fails it: keep
    the old API working beside the new, or make the change under a new major
    version's module path, such as `/v2`.
- Add tests for behaviour changes; event-sequence assertions preferred.
- The title is the changelog entry. A workflow labels each pull request
  from its title (`.github/pr-label.sh`), and the labels decide its section
  in the draft release and whether the next release is a minor or a patch:
  `feat`, or `!` after the scope, raises the minor; anything else, the
  patch. Retitling a pull
  request relabels it. A title with no Conventional Commit type gets no
  label, and falls outside every section.

## Releasing

A release is cut by the Release workflow, started by hand from `main`,
with a dry run first. [RELEASING.md](./RELEASING.md) has the steps, and
`just release-prove vX.Y.Z` proves a release locally without publishing it.
