package pipeline

import (
	"fmt"
	"time"

	"github.com/ruffel/pipeline/internal/clockhook"
)

// defaultHeartbeat is how often [StepContext.Heartbeat] reports when it is
// given no interval.
const defaultHeartbeat = time.Minute

// Heartbeat calls fn and, until it returns, reports every interval that it
// is still running, so that whoever is watching a call that is silent for
// minutes, such as applying a configuration, provisioning a machine or a
// large schema change, can tell it from one that has hung.
//
// Each report is a [StepContext.Progress] on the task named key, with no
// total and a message such as "still running (2m0s)": the time since
// Heartbeat was called, to the second. Their Started is when Heartbeat was
// called, unless the step reported on key before. A call that returns
// within the first interval reports nothing. An interval of zero or less is
// a minute.
//
// The interval is timed on the run's [Clock], so a test's clock drives it.
// Heartbeat returns what fn returns, unchanged, and only once it has stopped
// reporting: nothing is reported for fn after Heartbeat returns. A panic in
// fn is not recovered here: reports stop, and it goes on up to the step, as
// a panic in Run would.
//
// fn is given no context: it is the step's own work, and uses the context
// the step's Run was given. A Heartbeat after the step has returned calls fn
// and reports nothing.
func (s *StepContext) Heartbeat(key string, interval time.Duration, fn func() error) error {
	if s.r == nil {
		return fn()
	}

	if interval <= 0 {
		interval = defaultHeartbeat
	}

	// The start and the first wait are taken before fn runs, so time fn
	// spends before the reporting goroutine is scheduled still counts.
	clock := s.r.clock
	start := clock.Now()
	due := clock.After(interval)

	done := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		s.beat(key, interval, start, due, done)
	}()

	defer func() {
		close(done)
		<-stopped
	}()

	return fn()
}

// beat reports that the task named key, started at start, is still running
// each time due fires, waiting interval again after each, until done is
// closed. A report that fell due before done was closed is still made, so a
// test that moves the clock on and then lets fn return sees every report it
// moved the clock past.
func (s *StepContext) beat(key string, interval time.Duration, start time.Time, due <-chan time.Time, done <-chan struct{}) {
	clock := s.r.clock

	for {
		select {
		case <-due:
		case <-done:
			// due may have fired as done closed: report it before stopping.
			select {
			case <-due:
				s.report(key, start)
			default:
				// Nothing will receive from due: a test's clock can forget it.
				if release := clockhook.Release; release != nil {
					release(clock, due)
				}
			}

			return
		}

		s.report(key, start)

		due = clock.After(interval)
	}
}

// report says the task named key, started at start, is still running.
func (s *StepContext) report(key string, start time.Time) {
	elapsed := s.r.clock.Now().Sub(start).Round(time.Second)
	s.startTask(key, start)
	s.Progress(key, fmt.Sprintf("still running (%s)", elapsed), 0, 0)
}

// startTask has the task named key start at, unless the step has reported
// on it already, so that its reports say when the call began rather than
// when the first of them was made.
func (s *StepContext) startTask(key string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, reported := s.tasks[key]; reported || s.closed {
		return
	}

	if s.tasks == nil {
		s.tasks = map[string]time.Time{}
	}

	s.tasks[key] = at.UTC()
}
