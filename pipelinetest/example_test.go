package pipelinetest_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
	"github.com/ruffel/pipeline/pipelinetest"
)

// exampleT stands in for the *testing.T a test passes to RunStep, which an
// example does not have.
type exampleT struct {
	testing.TB
}

func (exampleT) Helper()                  {}
func (exampleT) Context() context.Context { return context.Background() }

func (exampleT) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf(format, args...))
}

// A restore step falls back to a clean install when the backup ran but
// recorded no archive. Ran puts the backup in the plan with nothing
// recorded; without it, Recorded would fail with ErrUnknownPath.
func ExampleRan() {
	restore := pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		var archive string

		found, err := getValue(sc, "upgrade/backup", "archive", &archive)
		if err != nil {
			return err
		}

		if !found {
			sc.Info("no archive: installing clean")

			return nil
		}

		sc.Info("restoring " + archive)

		return nil
	}))

	var t exampleT // In a test, the test's *testing.T.

	r := pipelinetest.RunStep(t, restore,
		pipelinetest.Under("upgrade"),
		pipelinetest.Ran("upgrade/backup"))
	fmt.Println(r.Err, r.Messages())

	r = pipelinetest.RunStep(t, restore,
		pipelinetest.Under("upgrade"),
		pipelinetest.Given("upgrade/backup", "archive", "/var/backup.tar"))
	fmt.Println(r.Err, r.Messages())

	r = pipelinetest.RunStep(t, restore, pipelinetest.Under("upgrade"))
	fmt.Println(r.Element().Status)
	// Output:
	// <nil> [no archive: installing clean]
	// <nil> [restoring /var/backup.tar]
	// failed
}

// A recording of a deploy that failed and was resumed replays through the
// plain observer, one attempt at a time, as each attempt showed it. In a
// test, Golden would compare the text with a file under testdata.
func ExamplePlay() {
	var t exampleT // In a test, the test's *testing.T.

	events := pipelinetest.ReadJournal(t, "testdata/deploy.jsonl")
	attempts := pipeline.SplitAttempts(events)
	fmt.Println(len(attempts), "attempts")

	pipelinetest.Play(t, attempts[1], plain.New(os.Stdout))
	// Output:
	// 2 attempts
	// ▶ deploy
	//   ↻ resuming after attempt 1, which failed
	//   ⊘ build — earlier-attempt
	//   ⊘ nodes — settled
	//     │ migrate: applying 0042_add_index
	//   ✓ migrate (1s)
	// ✓ deploy passed (1s)
}
