// Package clockhook lets package pipelinetest's FakeClock forget a wait that
// nothing will receive from: a step's timeout once its try has ended. It is
// internal so that it is not part of pipeline's API.
package clockhook

import "time"

// Release, if set, is called with a run's clock and a channel its After
// returned, once the run no longer waits on the channel. Package
// pipelinetest sets it.
var Release func(clock any, ch <-chan time.Time) //nolint:gochecknoglobals // Filled in by package pipelinetest, which pipeline cannot import.
