package main

import (
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
)

// These tests run the commands on site.jsonl in a directory of their own, as
// the tool does in the directory it is run from, so none of them is parallel.

// exv08Start runs plan with the run command in the background, and returns
// what run returns once it has.
func exv08Start(t *testing.T, plan *pipeline.Plan) <-chan error {
	t.Helper()

	done := make(chan error, 1)

	go func() {
		done <- run(t.Context(), plan, pipeline.NewPlainObserver(io.Discard), "")
	}()

	return done
}

// exv08AwaitGates waits until n gates of the run on site.jsonl are waiting.
func exv08AwaitGates(t *testing.T, n int) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		if st, err := pipeline.Inspect(journal); err == nil && len(st.WaitingGates()) == n {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("%d gates did not come to be waiting", n)
}

// exv08Finished returns what the run in the background returned.
func exv08Finished(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not finish")

		return nil
	}
}

func exv08Exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// --stop-after stops the run once the step has finished, and the run is a
// success: a later run carries on from there.
func TestRun_StopsAfterAStep(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	if err := run(t.Context(), plan, pipeline.NewPlainObserver(io.Discard), "style.css"); err != nil {
		t.Fatalf("a run stopped after style.css returned %v", err)
	}

	if !exv08Exists("style.css") || exv08Exists("index.html") {
		t.Error("the run did not stop straight after style.css")
	}

	st, err := pipeline.Inspect(journal)
	if err != nil {
		t.Fatal(err)
	}

	last := st.Attempts[len(st.Attempts)-1]
	if last.Outcome != pipeline.OutcomeStopped || last.Stop == nil || last.Stop.Who != "publish/style.css" {
		t.Errorf("the attempt is %s, stopped by %+v", last.Outcome, last.Stop)
	}

	// The next run, without the flag, carries on to the gate.
	done := exv08Start(t, plan)

	exv08AwaitGates(t, 1)

	if err := approve(t.Context(), "publish/go-live"); err != nil {
		t.Fatal(err)
	}

	if err := exv08Finished(t, done); err != nil {
		t.Fatal(err)
	}

	if !exv08Exists("index.html") {
		t.Error("the resumed run did not write index.html")
	}
}

// A path the run can't stop after is refused before anything runs.
func TestRun_RefusesABadStopAfter(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"nope", "go-live", "publish"} {
		err := run(t.Context(), plan, pipeline.NewPlainObserver(io.Discard), path)
		if !errors.Is(err, pipeline.ErrBadStopAfter) {
			t.Errorf("--stop-after %s: %v, want ErrBadStopAfter", path, err)
		}
	}

	if exv08Exists("style.css") {
		t.Error("a refused run wrote style.css")
	}
}

// approve, given no gate, approves the only one waiting.
func TestApprove_ApprovesTheOnlyWaitingGate(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	done := exv08Start(t, plan)

	exv08AwaitGates(t, 1)

	if err := approve(t.Context(), ""); err != nil {
		t.Fatal(err)
	}

	if err := exv08Finished(t, done); err != nil {
		t.Fatal(err)
	}

	if !exv08Exists("index.html") {
		t.Error("the run did not go on past the gate")
	}
}

// approve, given no gate, says so when there is none to approve.
func TestApprove_SaysWhenNoGateIsWaiting(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := approve(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "no journal") {
		t.Errorf("with no journal: %v", err)
	}

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	if err := run(t.Context(), plan, pipeline.NewPlainObserver(io.Discard), "style.css"); err != nil {
		t.Fatal(err)
	}

	if err := approve(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "no gate is waiting") {
		t.Errorf("with the run stopped before the gate: %v", err)
	}
}

// approve, given no gate, lists the gates when several are waiting, and
// approves none of them.
func TestApprove_ListsTheGatesWhenSeveralAreWaiting(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := pipeline.NewPlan("publish",
		pipeline.Group("sign-off",
			pipeline.Gate("legal", pipeline.GateOptions{Prompt: "Legal sign-off?"}),
			pipeline.Gate("design", pipeline.GateOptions{Prompt: "Design sign-off?"}),
		).Parallel(2),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
	if err != nil {
		t.Fatal(err)
	}

	done := exv08Start(t, plan)

	exv08AwaitGates(t, 2)

	err = approve(t.Context(), "")
	if err == nil {
		t.Fatal("approve picked one of two gates")
	}

	for _, gate := range []string{"publish/sign-off/legal", "publish/sign-off/design"} {
		if !strings.Contains(err.Error(), gate) {
			t.Errorf("%q does not list %s", err, gate)
		}
	}

	// Named, each is approved, and the run goes on.
	for _, gate := range []string{"publish/sign-off/legal", "publish/sign-off/design"} {
		if err := approve(t.Context(), gate); err != nil {
			t.Fatal(err)
		}
	}

	if err := exv08Finished(t, done); err != nil {
		t.Fatal(err)
	}
}

// stop11Run runs plan with the run command, stopping after stopAfter, and
// calls during once a gate of the run is waiting, from a goroutine of its
// own, as another process would.
func stop11Run(t *testing.T, plan *pipeline.Plan, stopAfter string, during func()) error {
	t.Helper()

	asked := make(chan struct{})

	go func() {
		defer close(asked)

		// Not exv08AwaitGates, which can't fail the test from here.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if st, err := pipeline.Inspect(journal); err == nil && len(st.WaitingGates()) == 1 {
				during()

				return
			}
		}

		t.Error("the gate did not come to be waiting")
	}()

	err := run(t.Context(), plan, pipeline.NewPlainObserver(io.Discard), stopAfter)

	<-asked

	return err
}

// stop11Unfinished fails the test unless err says the run stopped short of
// where it was asked to, and the last attempt was stopped by.
func stop11Unfinished(t *testing.T, err error, by string) {
	t.Helper()

	if err == nil || !strings.Contains(err.Error(), "stopped: run again to resume") {
		t.Errorf("a run stopped before index.html returned %v, want it told to run again", err)
	}

	if !errors.Is(err, pipeline.ErrStopped) {
		t.Errorf("%v does not match ErrStopped", err)
	}

	if exv08Exists("index.html") {
		t.Error("the run wrote index.html")
	}

	st, err := pipeline.Inspect(journal)
	if err != nil {
		t.Fatal(err)
	}

	last := st.Attempts[len(st.Attempts)-1]
	if last.Outcome != pipeline.OutcomeStopped || last.Stop == nil || last.Stop.By != by {
		t.Errorf("the attempt is %s, stopped by %+v, want by %s", last.Outcome, last.Stop, by)
	}
}

// A stop that another process asks for before the run reaches the step
// --stop-after names is not the stop asked for: the run is unfinished.
func TestRun_StopAfterAndAStopByAnotherProcess(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	err = stop11Run(t, plan, "index.html", func() {
		if err := pipeline.RequestStop(t.Context(), journal, pipeline.StopGraceful, "another process"); err != nil {
			t.Error(err)
		}
	})

	stop11Unfinished(t, err, "control")
}

// A gate whose timeout stops the run before it reaches the step --stop-after
// names leaves the run unfinished too.
func TestRun_StopAfterAndAGateTimeout(t *testing.T) {
	t.Chdir(t.TempDir())

	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("style.css", file{"style.css", "h1 { color: teal }\n"}),
		pipeline.Gate("go-live", pipeline.GateOptions{
			Prompt: "Publish index.html?", Timeout: 10 * time.Millisecond, OnTimeout: pipeline.TimeoutStop,
		}),
		pipeline.Effect("index.html", file{"index.html", "<h1>hello</h1>\n"}),
	)
	if err != nil {
		t.Fatal(err)
	}

	err = run(t.Context(), plan, pipeline.NewPlainObserver(io.Discard), "index.html")

	stop11Unfinished(t, err, "timeout")
}

// Ctrl-C before the run reaches the step --stop-after names leaves the run
// unfinished.
func TestRun_StopAfterAndCtrlC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a process can't send itself os.Interrupt on Windows")
	}

	t.Chdir(t.TempDir())

	plan, err := newPlan()
	if err != nil {
		t.Fatal(err)
	}

	// The gate waits only once run has called HandleSignals, so the signal
	// is the run's to handle, and does not end the test.
	err = stop11Run(t, plan, "index.html", func() {
		self, err := os.FindProcess(os.Getpid())
		if err == nil {
			err = self.Signal(os.Interrupt)
		}

		if err != nil {
			t.Error(err)
		}
	})

	stop11Unfinished(t, err, "stopper")
}
