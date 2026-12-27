# Releasing

This repository holds two modules:

- `github.com/ruffel/pipeline`: the core module, tagged `vX.Y.Z`
- `github.com/ruffel/pipeline/observers/terminal`: the styled terminal
  view, tagged `observers/terminal/vX.Y.Z`

They are released together and share a version number. What a release may
change is in [docs/stability.md](./docs/stability.md). The API Compatibility check in CI
reports what a pull request changes in either module's API. It fails one that
changes it incompatibly only when the latest release is v1 or later.

## Cutting a release

Run the **Release** workflow from `main`, from the repository's Actions
tab or with `gh`. It publishes nothing unless told to, so start with a dry
run:

```bash
gh workflow run release.yaml --ref main -f version=v0.7.0
```

The draft release, which Release Drafter keeps current as pull requests
merge, names the version to use: `gh release list` shows it. It never
names a new major version, so v1.0.0 was chosen by hand. When the dry
run passes, cut the release:

```bash
gh workflow run release.yaml --ref main -f version=v0.7.0 -f dry-run=false
```

The run:

1. checks that the version is well formed, unused, and newer than the last
   one not retracted;
2. runs everything CI runs;
3. tags both modules locally and builds a consumer of them;
4. waits for approval, then pushes both tags together, or neither;
5. builds a consumer again, this time from the public module proxy.

Then publish the draft release, attached to the `v0.7.0` tag. Release
Drafter rewrites the draft on every push to main, so edit the notes just
before publishing rather than earlier. A release that changes something a
tool has to act on also gets its notes in UPGRADING.md, in the pull request
that makes the change.

`just release-prove v0.7.0` runs step 3 alone on your own machine, against
the commit checked out, and leaves no tags behind. It needs a clone with
its full history.

## Where the tags point

`observers/terminal` depends on the core module, and Go resolves that
dependency by version rather than by directory. During development the two
find each other through `go.work`, which a consumer does not have. What a
consumer gets is whatever `observers/terminal/go.mod` names. A submodule
tagged without changing that would bring a consumer some other core than
the one released with it: a commit on main, or an earlier release.

So `vX.Y.Z` is the commit on main the workflow ran from, and
`observers/terminal/vX.Y.Z` is a child of it that changes only
`observers/terminal/go.mod` and `go.sum`, to require that core version. The
child is never merged: nothing on main has to change for a release, and
there is no moment when one module is published and the other is not.
`.github/release.sh` makes both, and says how it learns the core's checksum
before the core is public.

Main's own `observers/terminal/go.mod` is not what a release ships, so it
can require an unreleased core: during a cycle, `just sync-submodules`
points it at the latest commit on main, as a pseudo-version, so the
terminal view can draw what the core adds before both are released. Run it
in an ordinary pull request once the core change has landed; it tidies the
examples' `go.mod` too. `just terminal-require v0.7.0` points it at a
released core instead. Either way, the tag the release makes requires the
core version it is released with.

## Repository settings it relies on

- An environment named `release`, with a required reviewer and limited to
  the `main` branch. Without one, GitHub creates it unprotected, and step 4
  does not wait.
- A tag ruleset that blocks updating and deleting `v*` and
  `observers/terminal/v*`.

## If something goes wrong

Nothing is public until step 4, so a failure before it needs only a fix
and another run.

After it, a version is permanent: the proxy keeps serving it whatever
becomes of the tag. Publish a corrected patch version instead, and add the
bad version to a `retract` block in `go.mod`, and in
`observers/terminal/go.mod`, so the go command steers consumers off it. If
only the last step failed, the proxy may have been slow; check again
without a new tag:

```bash
gh workflow run release-verify.yaml -f version=v0.7.0
```

### Returning to a lower version

The go command reads retractions from the highest version of a module and
from no other. So a release with a lower number than the one it replaces
cannot retract it: the retraction needs a higher version of its own, which
retracts itself too, and goes out first.

That is how v1.0.0 was retracted. v1.0.1 is v1.0.0 with
`retract [v1.0.0, v1.0.1]` in both `go.mod` files, and nothing else for a
consumer. Once it is public the latest version is v0.11.0 again, and the
next release is v0.12.0. The Release workflow refuses v0.12.0 until then,
because it reads retractions as the go command does. Three things to know:

- Release Drafter counts on from the last release it finds, so it may name
  a v1 version in the draft. Type the version by hand.
- The `retract` lines stay in both `go.mod` files, so that the next v1
  release, which becomes the highest version, still carries them.
- v1.0.0 and v1.0.1 cannot be used again. The next v1 release is v1.1.0.
