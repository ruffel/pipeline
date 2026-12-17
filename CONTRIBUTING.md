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

The documentation has five parts, each with its own job:

- **README.md** teaches: a tutorial, then a tour of the features.
- **docs/reference.md** has the rules in full.
- **DESIGN.md** says why it works the way it does, and what it leaves out.
- **JOURNAL.md** documents the event format for readers outside Go.
  `journal_doc_test.go` fails if it misses an event kind or field.
- **UPGRADING.md** says what each release changes for a tool built on the
  one before.

## Workflow

```bash
just                   # test and lint the core and observers/terminal
just build-examples    # build the examples and run their tests
just check-clean       # fmt + tidy must leave no diff (enforced in CI)
just vet-windows       # compile for Windows: the package must build there
just build-standalone  # build observers/terminal against the core it requires
just example 1         # run an example by its number
```

## Changing behaviour

- **Say it where people read it.** Update the godoc, and README.md or
  docs/reference.md where they cover the behaviour.
- **Note what a tool has to act on.** A change that a working tool has to
  act on, such as a run that now fails where it passed, gets a note in
  UPGRADING.md under the release it ships in.
- **Keep the journal readable.** Every release reads journals written by
  every earlier one. A new event kind or field that only informs viewers
  keeps the schema version. One that changes what replay computes needs a
  new one, so that older programs refuse the journal instead of misreading
  it: see `SchemaVersion`. Either way, add it to JOURNAL.md.
- **Keep the examples working.** They are what people copy, so CI lints them
  with the same rules as the core.
- **Change the README's code and its compiled copy together.** Every Go
  block in README.md is compiled from `examples/internal/readme`, and
  `readme_doc_test.go` fails when a block is not found there as written.

### observers/terminal and a core change

`observers/terminal` requires a released version of the core, and CI builds
it that way (`just build-standalone`). If it needs a core change, land the
core change first, then run `just sync-submodules` to point it at that
commit.

## Pull requests

- Keep PRs small and focused.
- Use conventional commit titles: `type(scope): Imperative subject`
  (e.g. `fix(core): Strip context cancellation during event emission`).
  - Types in use: `feat`, `fix`, `docs`, `test`, `refactor`, `build`,
    `chore`.
  - Scopes in use: `core`, `terminal`, `examples`, `ci`, `deps`, `release`,
    or none for a change across the repo.
  - Add `!` after the scope, as in `feat(core)!:`, for a change a working
    tool has to act on.
- Add tests for behaviour changes; event-sequence assertions preferred.
- The title is the changelog entry. A workflow labels each pull request
  from its title (`.github/pr-label.sh`), and the labels decide its section
  in the draft release and whether the next release is a minor or a patch:
  `feat`, or `!` after the scope, raises the minor. Retitling a pull
  request relabels it. A title with no Conventional Commit type gets no
  label, and falls outside every section.

## Releasing

1. Run `just prepare-release vX.Y.Z`, which points `observers/terminal` at
   the version about to be released, and merge that.
2. Publish the release on GitHub, from the draft that Release Drafter keeps.
   The release workflow tests it, checks that `observers/terminal` requires
   that version, and tags the submodule.
3. Once the tag exists, run `just tidy` and merge the `go.sum` entries it adds
   to `observers/terminal`.
