// Package progress is the recipe "Progress on page load": a stream that gives
// a viewer who joins late the progress made so far, and what the viewer keeps
// of it.
package progress

import (
	"context"

	"github.com/ruffel/pipeline"
)

// stream sends every event a page draws, from the journal's first to those yet
// to come: where the steps stand, and the progress they report. It passes over
// old output and messages without decoding them.
func stream(ctx context.Context, j *pipeline.Journal, send func(pipeline.Event)) error {
	_, err := j.Follow(ctx, pipeline.FollowOptions{
		History:        pipeline.HistoryLifecycle,
		HistoryInclude: []pipeline.EventKind{pipeline.EventProgress},
		KeepFollowing:  true,
	}, pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) { send(e) }))

	return err
}

// bars are the progress a page draws under its steps: the latest report on
// each task of each running step, by the step's path and the task's key.
type bars map[string]map[string]pipeline.Event

func (b bars) apply(e pipeline.Event) {
	switch e.Kind { //nolint:exhaustive // The rest change no bar.
	case pipeline.EventProgress:
		if b[e.Path] == nil {
			b[e.Path] = map[string]pipeline.Event{}
		}

		b[e.Path][e.Key] = e
	case pipeline.EventStepFinished:
		delete(b, e.Path)
	case pipeline.EventRunStarted:
		clear(b) // The attempt before was killed, if any are left.
	}
}
