package pipelinetest

import (
	"context"
	"testing"

	"github.com/ruffel/pipeline"
)

// ReadJournal reads the journal file at path, such as a recording checked in
// under testdata, and returns its events, in journal order. It reads with
// [pipeline.ReadEvents], so it refuses what a run would refuse: a path that
// is not a regular file, a damaged line, or a journal from a newer release.
// A half-written last line is left out. Any of these fails the test at once.
//
// Reading needs no lock, so it works on every platform, file journals or
// not.
func ReadJournal(tb testing.TB, path string) []pipeline.Event {
	tb.Helper()

	events, _, err := pipeline.ReadEvents(path)
	if err != nil {
		tb.Fatalf("pipelinetest: reading %s: %v", path, err)
	}

	return events
}

// Play delivers events to the observers in order, each event to every
// observer before the next, as a run delivers them, with the test's
// context. It then waits for each observer that is a [pipeline.Flusher],
// such as a [pipeline.AsyncObserver], to deliver what it was given, for up
// to [pipeline.DefaultFlushTimeout] in all, and fails the test if one can't.
//
// The events are those the journal recorded, which are those a run's
// observers are given, so an observer shows what it would have shown live.
// Unlike a run, Play doesn't recover an observer's panic: the test fails
// with it.
func Play(tb testing.TB, events []pipeline.Event, observers ...pipeline.Observer) {
	tb.Helper()

	ctx := tb.Context()

	for _, e := range events {
		for _, o := range observers {
			o.OnEvent(ctx, e)
		}
	}

	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pipeline.DefaultFlushTimeout)
	defer cancel()

	for _, o := range observers {
		if f, ok := o.(pipeline.Flusher); ok {
			if err := f.Flush(flushCtx); err != nil {
				tb.Fatalf("pipelinetest: flushing an observer: %v", err)
			}
		}
	}
}
