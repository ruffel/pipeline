# pipeline

[![Go Reference](https://pkg.go.dev/badge/github.com/ruffel/pipeline.svg)](https://pkg.go.dev/github.com/ruffel/pipeline)
[![CI](https://github.com/ruffel/pipeline/actions/workflows/ci.yaml/badge.svg)](https://github.com/ruffel/pipeline/actions/workflows/ci.yaml)

Durable, resumable pipelines for Go.

Plan it, run it, kill it, resume it, roll it back, and watch it from another
terminal, all recorded in one journal file, with no server. It is for tools
that operators run against real systems: installers, upgrades, migrations,
failovers, data repairs.

![A run that fails, is resumed, and is then rolled back](./.vhs/demo.gif)

In the recording a run fails part-way, the next run carries on from the
failure, a rollback undoes all of it, and the journal remembers each attempt.
It is [examples/01-quickstart](./examples/01-quickstart).

It sits between a script and a workflow engine:

- Scripts and `errgroup` keep no record, so they can't resume after a failure
  or roll back.
- Workflow engines such as Temporal are durable, but need a server or a
  database.
- pipeline is a library: your tool links it, and the record is a file.

## Install

```bash
go get github.com/ruffel/pipeline
```

The styled terminal view is a separate module, so its dependencies stay opt-in:

```bash
go get github.com/ruffel/pipeline/observers/terminal
```

It needs Go 1.26, and is for Linux, macOS and the BSDs. It builds on Windows,
but `OpenJournal` returns an error there, so a run can only use a
`MemoryJournal()`.

## Quickstart: a command that resumes

This imports a file of orders in two steps. Every outcome is written to
`import.jsonl`, the journal, before the run moves on, so the next run knows
what is left. Put it in a module of its own:

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/cli"
	"github.com/ruffel/pipeline/observers/plain"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	plan, err := pipeline.NewPlan("import",
		pipeline.Effect("prepare", pipeline.StepFunc(prepare)),
		pipeline.Effect("load", pipeline.StepFunc(load)),
	)
	if err != nil {
		return err
	}

	j, err := pipeline.OpenJournal("import.jsonl")
	if err != nil {
		return err
	}
	defer j.Close()

	// The first Ctrl-C lets the running step finish, and the second cancels it.
	// Either way, the next run carries on.
	stopper := pipeline.NewStopper()
	defer cli.HandleSignals(stopper, cli.SignalOptions{})()

	_, err = pipeline.Run(ctx, plan, j,
		pipeline.WithObservers(plain.New(os.Stdout)), pipeline.WithStopper(stopper))

	return err
}

func prepare(context.Context, *pipeline.StepContext) error {
	return os.MkdirAll("warehouse", 0o700)
}

func load(_ context.Context, sc *pipeline.StepContext) error {
	orders, err := os.ReadFile("orders.csv")
	if err != nil {
		return err
	}

	sc.Info(fmt.Sprintf("loading %d bytes", len(orders)))

	return os.WriteFile("warehouse/orders.csv", orders, 0o600)
}
```

There is no `orders.csv` yet, so the first run fails. Make one, and run the
same command again:

```text
$ go run .
▶ import
  ✓ prepare
  ✗ load — open orders.csv: no such file or directory
✗ import failed — import/load: open orders.csv: no such file or directory (2ms)
import/load: open orders.csv: no such file or directory
exit status 1

$ echo "1,tea" > orders.csv
$ go run .
▶ import
  ↻ resuming after attempt 1, which failed
  ⊘ prepare — earlier-attempt
    │ load: [INFO] loading 6 bytes
  ✓ load
✓ import passed (1ms)
```

Each run is an **attempt** at the same import. The second skipped `prepare`,
marked `⊘`, because an earlier attempt had done it.

It is the same after the program crashes or is killed, or the machine reboots.
A step that was running when the process died is run again, so **a step's `Run`
must be safe to call again** on work it has already partly done, as these two
are.

A third run is refused, with "the journal's latest attempt already passed": this
import is finished. A journal holds one operation, so a tool names it after
the operation, such as `import-2026-12.jsonl`, and the next import gets a new
one. The [guide](./docs/guide.md) goes on from here, with steps that check
and undo their work, and `rollback` and `status` commands.

## Quickstart: a server

This server runs a deploy in the background. Any number of clients can watch
it, and one of them approves it half way. It needs a module of its own too:

```go
package main

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
)

func main() {
	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("build", say("compiling", "testing", "pushing")),
		pipeline.Gate("go-live", pipeline.GateOptions{Prompt: "Send users to it?"}),
		pipeline.Effect("switch", say("draining", "switching")),
	)
	if err != nil {
		log.Fatal(err)
	}

	j, err := pipeline.OpenJournal("deploy.jsonl")
	if err != nil {
		log.Fatal(err)
	}

	log.Fatal(http.ListenAndServe("127.0.0.1:8080", handler(plan, j)))
}

func handler(plan *pipeline.Plan, j *pipeline.Journal) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /start", func(w http.ResponseWriter, r *http.Request) {
		// The deploy outlives the request that starts it.
		ctx := context.WithoutCancel(r.Context())

		go func() {
			// If it started, how it ended is in the journal. If not, res is nil.
			if res, err := pipeline.Run(ctx, plan, j); res == nil {
				log.Print("not started: ", err)
			}
		}()

		w.WriteHeader(http.StatusAccepted)
	})

	mux.HandleFunc("GET /watch", func(w http.ResponseWriter, r *http.Request) {
		flush := func(context.Context, pipeline.Event) { _ = http.NewResponseController(w).Flush() }

		// Every attempt so far, and then each event as it is written.
		_, _ = j.Follow(r.Context(), pipeline.FollowOptions{KeepFollowing: true},
			plain.New(w), pipeline.ObserverFunc(flush))
	})

	mux.HandleFunc("POST /approve", func(w http.ResponseWriter, r *http.Request) {
		answer(w, j.Approve(r.Context(), "deploy/go-live", "web"))
	})

	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		answer(w, j.RequestStop(r.Context(), pipeline.StopGraceful, "web"))
	})

	// A page on another site could post here from a user's browser.
	return http.NewCrossOriginProtection().Handler(mux)
}

// answer says why the run would not do as it was asked, such as a gate that is
// not waiting.
func answer(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
	}
}

// say stands for real work: it takes a second over each line.
func say(lines ...string) pipeline.StepFunc {
	return func(ctx context.Context, sc *pipeline.StepContext) error {
		for _, line := range lines {
			if err := sc.Sleep(ctx, time.Second); err != nil {
				return err
			}

			sc.Info(line)
		}

		return nil
	}
}
```

With it running, watch from one terminal. Nothing shows until the deploy starts:

```bash
curl -N localhost:8080/watch
```

and start the deploy from another. It waits at `go-live` until it is approved:

```bash
curl -X POST localhost:8080/start
```

```bash
curl -X POST localhost:8080/approve
```

```text
▶ deploy
    │ build: [INFO] compiling
    │ build: [INFO] testing
    │ build: [INFO] pushing
  ✓ build (3.002s)
  ⏸ go-live — Send users to it?
  ▶ go-live approved by web (control)
  ✓ go-live (1.007s)
    │ switch: [INFO] draining
    │ switch: [INFO] switching
  ✓ switch (2.002s)
✓ deploy passed (6.015s)
```

Before you approve it, try `/stop`, and `/start` once the watcher shows that the
deploy has stopped. Or kill the server, run it again, watch again and then
`/start`. Either way the deploy carries on from where it was. A watcher is sent
every attempt from the first, so it sees what happened before it came.

`/start` answers before the run begins. If the run is refused, as it is while
one is in progress or once the deploy has passed, the server's log says why.

[examples/06-web](./examples/06-web) is this with pages for a browser, a
journal for each deploy, and a graceful shutdown.
[A run in your own process](./docs/reference.md#a-run-in-your-own-process) has
the rules.

## Steps

A step is a function, as above, or any value with a `Run` method. It can also
have a `Check`, which is asked before every `Run` whether the work is already
done, and an `Undo`, which a rollback calls:

```go
// folder is a step that makes a directory.
type folder string

// The compiler checks that folder has a Check and an Undo a run will call.
var (
	_ pipeline.Checker = folder("")
	_ pipeline.Undoer  = folder("")
)

func (f folder) Run(context.Context, *pipeline.StepContext) error {
	return os.MkdirAll(string(f), 0o700)
}

// Check reports whether the work is already done.
func (f folder) Check(context.Context, *pipeline.StepContext) (bool, error) {
	_, err := os.Stat(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// Undo takes the work back.
func (f folder) Undo(context.Context, *pipeline.StepContext) error {
	return os.RemoveAll(string(f))
}
```

A `Check` or an `Undo` with another signature is not one, and nothing would call
it, so have the compiler check them as here.

`pipeline.Rollback(ctx, plan, j)` takes the same plan and journal as `Run`, and
undoes what was done, last step first. Every step it reaches needs an `Undo`,
or a mark that says why it has none, such as
`pipeline.Effect("notify", notify).NoUndo("a message can't be unsent")`:
otherwise it refuses before it undoes anything.

A step has one of three kinds, which says what a resume does with it once it
has passed:

| Kind      | For                                       | Once it has passed, a resume…                                 |
| --------- | ----------------------------------------- | ------------------------------------------------------------- |
| `Effect`  | Work that changes the system once         | Asks its `Check`, if it has one, and otherwise skips it       |
| `Ensure`  | A setting that can drift between attempts | Applies it again, until the group or plan it is in has passed |
| `Observe` | Reading the system, such as a health check | Runs it again                                                |

A plan can hold two more things. A `Gate`, as in the server above, waits for
approval, and a `Group` holds steps, to run in order or in parallel. The
[guide](./docs/guide.md#bigger-plans) shows both.

## Limits

- **One machine and one user.** The journal is a file on one host, and its
  lock works on that host alone. Only the user who started a run can watch,
  approve or stop it from another process.
- **One operation per journal.** A journal grows with every attempt and is
  never compacted. Start a new one for the next operation.
- **A plan fixed before it runs.** There are no loops, and nothing adds steps
  during a run. A step can [run a plan of its
  own](./docs/recipes.md#a-plan-inside-a-step).

[Limits](./docs/reference.md#limits) has these in full.

## Documentation

- **[Guide](./docs/guide.md)**: builds a tool a step at a time, then covers
  groups, parallel work, gates, inputs, stopping, watching and testing.
- **[Recipes](./docs/recipes.md)**: steps and wrappers to copy.
- **[Reference](./docs/reference.md)**: the rules in full.
  [The run model](./docs/model.md) has them as tables.
- **[API reference](https://pkg.go.dev/github.com/ruffel/pipeline)**: every
  type and function.
- **[JOURNAL.md](./JOURNAL.md)**: the event format, for a reader in any
  language.
- **[DESIGN.md](./DESIGN.md)**: why it works the way it does, and what it
  leaves out.
- **[UPGRADING.md](./UPGRADING.md)**: what each release changes.

## Examples

They are numbered in the order to read them. Each runs with `go run .` from
its own directory, and says at the top of its `main.go` what to try.

1. **[01-quickstart](./examples/01-quickstart)**: the program the guide builds.
   Three steps with `Check` and `Undo`, and `run`, `rollback` and `status`
   commands
2. **[02-demo](./examples/02-demo)**: what a run shows. Groups, parallelism,
   progress, output, a step that runs a program, retries and a timeout, in
   each observer's format
3. **[03-runbook](./examples/03-runbook)**: a failover runbook with approval
   gates, descriptions, and resuming from the journal
4. **[04-detached](./examples/04-detached)**: a run that other terminals watch,
   approve and stop
5. **[05-migrate](./examples/05-migrate)**: a complete tool. A failure handler,
   a typed recorded value used by an `Undo` and the status command, inputs
   read back from the journal, a secret, a step with nothing of its own to
   undo, a heartbeat on a long silent step, a result for each migration, and
   tests that crash its steps
6. **[06-web](./examples/06-web)**: a server that runs operations in its own
   process. A browser starts one, watches it, approves its gate, stops it, and
   resumes it, also after the server has been restarted
7. **[07-viewer](./examples/07-viewer)**: a viewer in a browser, in a process
   of its own. Where every step stands, the events as they are written, and
   buttons to approve a gate or stop the run

## Stability

pipeline is at v0: a minor release can change the API, and
[UPGRADING.md](./UPGRADING.md) says what to do about each change that a
working tool can see. The journal is promised already, as an operation can
outlive the build that started it: a release reads and resumes every journal
written by v0.11.0 or later.

[Stability](./docs/stability.md) says what any release may change, and what
the journal's versions promise.
