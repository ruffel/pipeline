package invokerecipe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ruffel/invoke"
	"github.com/ruffel/invoke/fake"
	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
)

// invokeRecipeHandler is a fake command that prints out, and exits with the
// next of codes each time it runs, the last one from then on. It counts its
// runs in n.
func invokeRecipeHandler(n *atomic.Int32, out string, codes ...int) fake.Handler {
	return func(_ context.Context, _ invoke.Command, s *fake.Session) int {
		i := int(n.Add(1)) - 1
		_, _ = fmt.Fprintln(s.Stdout, out)

		return codes[min(i, len(codes)-1)]
	}
}

// invokeRecipeRetries counts the step's retries.
func invokeRecipeRetries(r *pipelinetest.StepRun) int {
	n := 0

	for _, e := range r.Events() {
		if e.Kind == pipeline.EventStepRetry {
			n++
		}
	}

	return n
}

// What the command prints is the step's output, line by line, in the journal.
func TestInvokeRecipe_OutputIsJournalled(t *testing.T) {
	t.Parallel()

	env := fake.New()
	env.Handle("build", func(_ context.Context, _ invoke.Command, s *fake.Session) int {
		_, _ = fmt.Fprintln(s.Stdout, "compiling")
		_, _ = fmt.Fprintln(s.Stdout, "linking")
		_, _ = fmt.Fprintln(s.Stderr, "warning: deprecated flag")

		return 0
	})

	r := pipelinetest.RunStep(t, pipeline.Effect("build", commandStep{Env: env, Cmd: invoke.New("build")}.Step()))
	if r.Err != nil {
		t.Fatal(r.Err)
	}

	if got, want := r.Stdout(), []string{"compiling", "linking"}; !slices.Equal(got, want) {
		t.Errorf("stdout is %q, want %q", got, want)
	}

	if got, want := r.Stderr(), []string{"warning: deprecated flag"}; !slices.Equal(got, want) {
		t.Errorf("stderr is %q, want %q", got, want)
	}
}

// A Check that exits 0 finds the work done, and the command isn't run.
func TestInvokeRecipe_ACheckThatExitsZeroSkipsTheStep(t *testing.T) {
	t.Parallel()

	var checks, runs atomic.Int32

	env := fake.New()
	env.Handle("status", invokeRecipeHandler(&checks, "up to date", 0))
	env.Handle("up", invokeRecipeHandler(&runs, "migrating", 0))

	r := pipelinetest.RunStep(t, pipeline.Effect("migrate", commandStep{
		Env: env, Cmd: invoke.New("up"), Check: invoke.New("status"),
	}.Step()))
	if r.Err != nil {
		t.Fatal(r.Err)
	}

	if el := r.Element(); el.Status != pipeline.StatusSkipped || el.Reason != pipeline.ReasonDone {
		t.Errorf("the step is %s (%s), want skipped (done)", el.Status, el.Reason)
	}

	if checks.Load() != 1 || runs.Load() != 0 {
		t.Errorf("checked %d and ran %d times, want 1 and 0", checks.Load(), runs.Load())
	}

	if got, want := r.Stdout(), []string{"up to date"}; !slices.Equal(got, want) {
		t.Errorf("stdout is %q, want %q", got, want)
	}
}

// A Check that exits 1 sends the step on to its command; one that exits with
// anything else can't tell, and fails the step with nothing run.
func TestInvokeRecipe_ACheckThatExitsNonZero(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		code   int
		status pipeline.Status
		runs   int32
	}{
		{code: 1, status: pipeline.StatusPassed, runs: 1},
		{code: 2, status: pipeline.StatusFailed, runs: 0},
	} {
		t.Run(fmt.Sprintf("exit %d", tc.code), func(t *testing.T) {
			t.Parallel()

			var checks, runs atomic.Int32

			env := fake.New()
			env.Handle("status", invokeRecipeHandler(&checks, "pending", tc.code))
			env.Handle("up", invokeRecipeHandler(&runs, "migrating", 0))

			r := pipelinetest.RunStep(t, pipeline.Effect("migrate", commandStep{
				Env: env, Cmd: invoke.New("up"), Check: invoke.New("status"),
			}.Step()))

			if el := r.Element(); el.Status != tc.status {
				t.Errorf("the step is %s, want %s (error: %v)", el.Status, tc.status, r.Err)
			}

			if runs.Load() != tc.runs {
				t.Errorf("the command ran %d times, want %d", runs.Load(), tc.runs)
			}
		})
	}
}

// A command that exits non-zero is an ordinary failure, so the step's Tries
// try it again.
func TestInvokeRecipe_ANonZeroExitIsTriedAgain(t *testing.T) {
	t.Parallel()

	var runs atomic.Int32

	env := fake.New()
	env.Handle("systemctl", invokeRecipeHandler(&runs, "restarting", 1, 1, 0))

	r := pipelinetest.RunStep(t, pipeline.Effect("restart", commandStep{
		Env: env, Cmd: invoke.New("systemctl", "restart", "app"),
	}.Step()).Tries(3, 0))
	if r.Err != nil {
		t.Fatal(r.Err)
	}

	if runs.Load() != 3 || invokeRecipeRetries(r) != 2 {
		t.Errorf("ran %d times with %d retries, want 3 and 2", runs.Load(), invokeRecipeRetries(r))
	}

	// Each try fails with an exit status, not a Permanent error.
	r = pipelinetest.RunStep(t, pipeline.Effect("restart", commandStep{
		Env: env, Cmd: invoke.New("false"),
	}.Step()).Tries(2, 0))

	var exit *invoke.ExitError
	if !errors.As(r.Err, &exit) || exit.Code != 1 || invokeRecipeRetries(r) != 1 {
		t.Errorf("got %v after %d retries, want exit status 1 after 1", r.Err, invokeRecipeRetries(r))
	}
}

// A command that can't be run, such as one that isn't there, fails the step at
// once, whatever tries it has left.
func TestInvokeRecipe_ACommandThatCantRunIsNotTriedAgain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		cmd  invoke.Command
		want error
	}{
		{name: "not found", cmd: invoke.New("no-such-command"), want: invoke.ErrNotFound},
		{name: "no workdir", cmd: invoke.Command{Path: "true", Dir: "/no/such/dir"}, want: invoke.ErrInvalidWorkdir},
		{name: "invalid", cmd: invoke.Command{Path: "true", Env: []string{"NOT AN ENTRY"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := pipelinetest.RunStep(t, pipeline.Effect("run", commandStep{Env: fake.New(), Cmd: tc.cmd}.Step()).Tries(3, 0))

			if _, ok := errors.AsType[*pipeline.PermanentError](r.Err); !ok {
				t.Fatalf("got %v, want a Permanent error", r.Err)
			}

			if tc.want != nil && !errors.Is(r.Err, tc.want) {
				t.Errorf("got %v, want %v", r.Err, tc.want)
			}

			if n := invokeRecipeRetries(r); n != 0 {
				t.Errorf("the step was tried again %d times", n)
			}
		})
	}
}

// A cancelled step's command is stopped, and the step fails with the context's
// error, not tried again.
func TestInvokeRecipe_CancellingStopsTheCommand(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	env := fake.New()
	env.Handle("long", func(ctx context.Context, _ invoke.Command, _ *fake.Session) int {
		cancel()
		<-ctx.Done()

		return 0
	})

	r := pipelinetest.RunStep(t, pipeline.Effect("long", commandStep{Env: env, Cmd: invoke.New("long")}.Step()).Tries(3, 0),
		pipelinetest.WithContext(ctx))

	if !errors.Is(r.Err, context.Canceled) || invokeRecipeRetries(r) != 0 {
		t.Errorf("got %v after %d retries, want context.Canceled after none", r.Err, invokeRecipeRetries(r))
	}
}

// onHost gives the password to the command in its environment, and Run masks
// it in what the command prints.
func TestInvokeRecipe_ThePasswordIsInTheEnvironmentAndMasked(t *testing.T) {
	t.Parallel()

	const password = "correct-horse-battery"

	var migrations atomic.Int32

	env := fake.New()
	env.Handle("/opt/app/bin/migrate", func(_ context.Context, cmd invoke.Command, s *fake.Session) int {
		got, _ := cmd.LookupEnv("DB_PASSWORD")
		if got != password || slices.Contains(cmd.Args, password) {
			_, _ = fmt.Fprintln(s.Stderr, "the password is not in the environment alone")

			return 2
		}

		if cmd.Args[0] == "status" {
			return 1 // Migrations are pending.
		}

		migrations.Add(1)
		// A careless program prints it.
		_, _ = fmt.Fprintln(s.Stdout, "connecting with "+got)

		return 0
	})
	env.Handle("systemctl", func(context.Context, invoke.Command, *fake.Session) int { return 0 })

	plan, err := pipeline.NewPlan("rollout", pipeline.Group("hosts", onHost("web1", env, pipeline.NewSecret(password))))
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	in := inputs{Hosts: []string{"web1"}, Password: pipeline.NewSecret(password)}

	if _, err := pipeline.Run(t.Context(), plan, j, pipeline.WithInputs(in)); err != nil {
		t.Fatal(err)
	}

	if migrations.Load() != 1 {
		t.Errorf("migrated %d times, want once", migrations.Load())
	}

	events, err := j.Events()
	if err != nil {
		t.Fatal(err)
	}

	printed := false

	for _, e := range events {
		if strings.Contains(fmt.Sprintf("%+v", e), password) {
			t.Errorf("the journal holds the password: %+v", e)
		}

		printed = printed || (e.Kind == pipeline.EventOutput && strings.HasPrefix(e.Line, "connecting with "))
	}

	if !printed {
		t.Error("the journal doesn't hold the command's output")
	}
}

// A host that can't be connected to stops the rollout before anything runs:
// here, one with no known_hosts to check its key against.
func TestInvokeRecipe_ARolloutConnectsToEveryHostFirst(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()

	err := rollout(t.Context(), j, inputs{Hosts: []string{"web1.example.net"}})
	if err == nil || !strings.HasPrefix(err.Error(), "web1.example.net: ") {
		t.Fatalf("got %v, want an error naming the host", err)
	}

	if events, err := j.Events(); err != nil || len(events) != 0 {
		t.Errorf("the journal holds %d events (%v), want none", len(events), err)
	}
}
