package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ruffel/pipeline"
)

// next10Advice is what a status command prints for next: which of its own
// commands to run.
func next10Advice(next pipeline.Next) string {
	var advice string

	switch next.Situation {
	case pipeline.SituationNothingRun:
		advice = "start it with: migrate run"
	case pipeline.SituationWaiting:
		advice = "approve it with: migrate approve " + next.Gates[0].Path
	case pipeline.SituationDraining, pipeline.SituationStopping:
		advice = "it is stopping; wait for it"
	case pipeline.SituationRunning, pipeline.SituationRollingBack:
		advice = "it is running; stop it with: migrate stop"
	case pipeline.SituationResume:
		advice = "resume it with: migrate run"
	case pipeline.SituationFinishRollback:
		advice = "finish the rollback with: migrate rollback"
	case pipeline.SituationFinished, pipeline.SituationRolledBack:
		advice = "nothing to do"
	default:
		// A situation a later release adds.
		advice = "see: migrate status"
	}

	switch next.Rollback {
	case pipeline.RollbackUndoes:
		advice += "\nor undo it with: migrate rollback"
	case pipeline.RollbackIrreversible:
		advice += "\nthere is no going back: " + next.PointOfNoReturn + " can't be undone"
	case pipeline.RollbackUndeclared:
		advice += "\nit can't be undone until the plan says how: " + strings.Join(next.Undeclared, ", ")
	case pipeline.RollbackBusy, pipeline.RollbackNothingToUndo, pipeline.RollbackRemoved:
	default:
	}

	return advice
}

// A status command decides which of its own commands to suggest from Next,
// rather than from the text of DescribeState.
func ExampleState_Next() {
	reindex := errors.New("reindex timed out")

	plan, err := pipeline.NewPlan("migrate",
		pipeline.Effect("backup", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })),
		pipeline.Effect("drop-columns", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return nil })).Irreversible(),
		pipeline.Effect("reindex", pipeline.StepFunc(func(context.Context, *pipeline.StepContext) error { return reindex })),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	journal := pipeline.MemoryJournal()

	st, err := journal.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Println(next10Advice(st.Next()))

	_, _ = pipeline.Run(context.Background(), plan, journal)

	st, err = journal.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	next := st.Next()
	fmt.Println(next.Situation, next.Rollback)
	fmt.Println(next10Advice(next))

	// Output:
	// start it with: migrate run
	// resume irreversible
	// resume it with: migrate run
	// there is no going back: migrate/drop-columns can't be undone
}
