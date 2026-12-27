package reference

import (
	"context"
	"errors"
	"log/slog"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/slogobs"
)

// followSome is from "Following a run": the lifecycle, and two kinds more.
func followSome(ctx context.Context, journal string, view pipeline.Observer) (*pipeline.State, error) {
	opts := pipeline.FollowOptions{
		History:        pipeline.HistoryLifecycle,
		HistoryInclude: []pipeline.EventKind{pipeline.EventCustom, pipeline.EventStepRetry},
	}

	return pipeline.Follow(ctx, journal, opts, view)
}

// launch is from "Following a run": it follows the attempt that start starts.
func launch(ctx context.Context, journal string, view pipeline.Observer, start func()) error {
	// Where the journal ends: zero when there is none yet.
	var after int64

	st, err := pipeline.Inspect(journal)

	switch {
	case err == nil:
		after = st.LastSeq
	case !errors.Is(err, pipeline.ErrNoJournal):
		return err
	}

	// Start the run in a process of its own, then follow what it writes.
	start()

	st, err = pipeline.Follow(ctx, journal, pipeline.FollowOptions{After: after, Next: true}, view)
	if err != nil {
		return err
	}

	if st.LastSeq == after {
		return errors.New("the attempt wrote nothing")
	}

	return nil
}

// attach is from "Following a run": it follows the latest attempt alone.
func attach(ctx context.Context, journal string, view pipeline.Observer) error {
	st, err := pipeline.Inspect(journal)
	if err != nil {
		return err
	}

	attempt := st.Attempts[len(st.Attempts)-1]

	st, err = pipeline.Follow(ctx, journal, pipeline.FollowOptions{
		After:   attempt.Seq - 1,
		Next:    true,
		History: pipeline.HistoryLifecycle,
	}, view)
	if err != nil {
		return err
	}

	if st.Live {
		return errors.New("the attempt is still running")
	}

	return nil
}

// logged is from "Logging a run through slog".
func logged(ctx context.Context, plan *pipeline.Plan, j *pipeline.Journal) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	_, err := pipeline.Run(ctx, plan, j,
		pipeline.WithObservers(slogobs.New(logger, slogobs.Options{})))

	return err
}
