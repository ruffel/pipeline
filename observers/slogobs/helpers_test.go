package slogobs_test

import (
	"context"
	"time"

	"github.com/ruffel/pipeline"
)

// nothing stands in for real work.
func nothing(context.Context, *pipeline.StepContext) error { return nil }

// always is an approver that approves at once, in the given name.
type always string

func (a always) Name() string { return "example" }

func (a always) Wait(context.Context, pipeline.GateInfo) (string, error) {
	return string(a), nil
}

// readyNow is a clock that stands still, and whose waits end at once.
type readyNow struct{}

func (readyNow) Now() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

func (c readyNow) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- c.Now()

	return ch
}

func putValue(s *pipeline.StepContext, key string, v any) error {
	return pipeline.Record[any]{Key: key}.Store(s, v)
}
