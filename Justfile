# Justfile for pipeline

MODULES := "observers/terminal"

# Default recipe
default: test lint

# Run all tests with race detection
test:
    go test -race ./... $(for mod in {{MODULES}}; do echo "./$mod/..."; done)

# Run linters
lint:
    golangci-lint run ./... $(for mod in {{MODULES}}; do echo "./$mod/..."; done)
    cd examples && golangci-lint run ./...

# Clean build artifacts
clean:
    go clean

# Run go fmt
fmt:
    go fmt ./...
    for mod in {{MODULES}}; do \
        (cd $mod && go fmt ./...); \
    done

# Run go mod tidy
tidy:
    go mod tidy
    for mod in {{MODULES}}; do \
        (cd $mod && go mod tidy); \
    done

# Check for clean git state after running fmt and tidy
check-clean: fmt tidy
    git diff --exit-code

# Build submodules with the workspace off, as a consumer resolves them.
# Fails when a submodule uses core APIs newer than the version it requires —
# run `just sync-submodules` to repoint them at the current core commit.
build-standalone:
    for mod in {{MODULES}}; do \
        (cd $mod && GOWORK=off go build ./...); \
    done

# Point submodules at the current origin/main core commit (pseudo-version).
# Use after landing a core change that a submodule depends on.
sync-submodules:
    #!/usr/bin/env bash
    set -euo pipefail
    sha="$(git rev-parse origin/main)"
    for mod in {{MODULES}}; do
        (cd "$mod" && GOWORK=off go get "github.com/ruffel/pipeline@${sha}" && GOWORK=off go mod tidy)
    done
    # The examples replace both modules with the local copies, but their
    # go.mod must still name at least what the submodules require.
    (cd examples && GOWORK=off go mod tidy)

# Compile the packages and their tests for Windows, without running them.
# File journals are unsupported there, but the package must still build.
vet-windows:
    GOOS=windows go vet ./... $(for mod in {{MODULES}}; do echo "./$mod/..."; done)

# Build the examples and run their tests (they are not covered by `test`)
build-examples:
    cd examples && go build ./... && go test ./...

# Compile the examples and their tests for Windows, as vet-windows does the
# packages: what people copy from them must build there too.
vet-windows-examples:
    cd examples && GOOS=windows go vet ./...

# Tags the commit checked out, builds both modules from those tags the way
# a consumer would, and removes the tags again. Uncommitted changes are not
# part of it. The release itself is cut by the Release workflow, which runs
# the same script: see RELEASING.md.
#
# Prove a release of both modules without publishing it (e.g. v0.7.0)
release-prove version:
    .github/release.sh "{{ version }}"

# Not part of releasing: the submodule's tag already requires the core it
# was released with. Main needs this only once the submodule uses what that
# core release added. Commit the result on a branch, as any other change.
#
# Point main's copy of observers/terminal at a released core version
terminal-require version:
    cd observers/terminal && go mod edit -require=github.com/ruffel/pipeline@{{ version }} && GOWORK=off go mod tidy

# Run an example by its number: `just example 2`, `just example 5 status`
# (02-demo's run fails on purpose, so the exit status is ignored)
example n *args:
    -cd examples/0{{ n }}-* && go run . {{ args }}

# Regenerate the README demo GIF
gif:
    vhs .vhs/demo.tape