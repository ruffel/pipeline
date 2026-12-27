package pipeline

import (
	"context"
	"fmt"
)

// RequestStop asks the attempt in progress on j to stop, as the function
// [RequestStop] does for a journal named by its path. It is for the program
// that is running the attempt, such as a server that runs operations in the
// background and stops one when a request asks it to. It works on a
// [MemoryJournal] too.
//
// who says who is asking, and mode is [StopGraceful] or [StopCancel]. The
// journal records the request as it does one made by path, its By "control",
// but without a UID: no file was written, so no user owned one.
//
// RequestStop returns nil once the journal has the request, or if the attempt
// was already asked to stop the same way (a cancel answers a graceful stop
// too). It returns [ErrNotRunning] when no attempt is in progress on j, or when
// the attempt ended without recording the request. It returns the context's error when ctx is
// done first; the request may still be acted on.
//
// Don't call it from one of the run's own observers: the run waits for the
// observer, and so can't record the request. Call it from a goroutine.
func (j *Journal) RequestStop(ctx context.Context, mode StopMode, who string) error {
	if _, err := controlFile(mode); err != nil {
		return err
	}

	r, err := j.asked(ctx, controlRequest{Who: who})
	if err != nil {
		return fmt.Errorf("pipeline: request stop: %w", err)
	}

	if r == nil {
		return ErrNotRunning
	}

	req := StopRequest{Mode: mode, By: byControl, Who: who}
	asked := r.stop

	if mode == StopCancel {
		asked = r.cancelAsked
	}

	asked.fire(req)

	// A cancel in the journal answers a graceful stop too.
	return r.until(ctx, asked.written, r.cancelAsked.written)
}

// Approve approves the gate at the path gate in the attempt in progress on j,
// as the function [Approve] does for a journal named by its path. It is for
// the program that is running the attempt, such as a server whose users
// approve a gate in a browser. It works on a [MemoryJournal] too, and can
// release any gate, whether or not it has Approvers. who says who approved.
//
// The journal records the approval as it does one made by path, its By
// "control", but without a UID: no file was written, so no user owned one.
//
// Approve returns nil once the journal has the gate released by an approval,
// whichever approver gave it. It returns [ErrGateNotWaiting] when the gate is
// not waiting, or stops waiting without an approval: its timeout released it,
// or a stop or cancel ended its wait. It returns [ErrNotRunning] when no
// attempt is in progress on j. It returns the context's error when ctx is
// done first; the approval may still be acted on.
//
// Don't call it from one of the run's own observers: the run waits for the
// observer, and so can't release the gate. Call it from a goroutine.
func (j *Journal) Approve(ctx context.Context, gate, who string) error {
	req := controlRequest{Who: who, Gate: gate}

	r, err := j.asked(ctx, req)
	if err != nil {
		return fmt.Errorf("pipeline: approve: %w", err)
	}

	if r == nil {
		return ErrNotRunning
	}

	g := r.approveGate(req)
	if g == nil {
		return ErrGateNotWaiting
	}

	if err := r.until(ctx, g.ended, nil); err != nil {
		return err
	}

	if !g.approved {
		return ErrGateNotWaiting
	}

	return nil
}

// asked checks a request before it is made, and returns the attempt in
// progress on j that it is for, or nil if there is none.
func (j *Journal) asked(ctx context.Context, req controlRequest) (*runner, error) {
	if err := j.usable(); err != nil {
		return nil, err
	}

	// Held to what a request made by path is, though no file is written.
	if _, err := encodeRequest(req); err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return j.running.Load(), nil
}

// takeRequests has the attempt take the requests made through its journal,
// until the function it returns is called at the attempt's end. Whoever is
// still waiting for an answer then has it.
func (r *runner) takeRequests() func() {
	r.journal.running.Store(r)

	return func() {
		r.journal.running.Store(nil)
		close(r.over)
	}
}

// until waits for a or b to be closed, or fails if the attempt ends or ctx is
// done first. Either may be nil.
func (r *runner) until(ctx context.Context, a, b <-chan struct{}) error {
	var err error

	select {
	case <-a:
	case <-b:
	case <-r.over:
		err = ErrNotRunning
	case <-ctx.Done():
		err = ctx.Err()
	}

	// Of several that are ready one is taken at random: the answer wins.
	if closed(a) || closed(b) {
		return nil
	}

	return err
}

// closed reports whether ch is closed. A nil channel is not.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
