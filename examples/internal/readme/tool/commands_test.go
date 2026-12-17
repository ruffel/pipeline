package main

import (
	"errors"
	"io"
	"os"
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
