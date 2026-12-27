// Package classify is the reference's "Classifying errors": a wrapper that
// gives a step's error, when it has no code of its own, the code and details
// of the first of the tool's classifiers that recognises it, so that the
// journal records them with the failure. The hosts are stubs; the code the
// reference shows is real.
package classify

import (
	"context"
	"errors"
	"net"

	"github.com/ruffel/pipeline"
)

// A Class is what a classifier makes of an error: a stable code, and details
// for an operator.
type Class struct {
	Code    string
	Details any
}

// A Classifier returns the class of an error it recognises, anywhere in the
// error's chain.
type Classifier func(err error) (Class, bool)

// Classifiers are a tool's classifiers, asked in order: the first that
// recognises an error gives its class.
type Classifiers []Classifier

// Classify returns err with the class the first classifier that recognises
// it gives, or err as it is: nil, an error with a code of its own, one that
// no classifier recognises, and one that came once ctx had ended. That last
// is the step's own Timeout, or a cancel, which the journal records as such:
// not something the host did.
func (cs Classifiers) Classify(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || hasCode(err) {
		return err
	}

	for _, c := range cs {
		if class, ok := c(err); ok {
			return &classifiedError{err: err, class: class}
		}
	}

	return err
}

// Step wraps inner so that an error from its Run, Check or Undo is
// classified.
func (cs Classifiers) Step(inner pipeline.Step) pipeline.Step {
	run := func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
		return cs.Classify(ctx, next(ctx, sc))
	}

	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Run: run,
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			done, err := next(ctx, sc)

			return done, cs.Classify(ctx, err)
		},
		Undo: run,
	})
}

// Effect is pipeline.Effect, with the step wrapped. Build every step of a
// plan, failure handlers included, with Effect, Ensure and Observe.
func (cs Classifiers) Effect(name string, step pipeline.Step) pipeline.StepNode {
	return pipeline.Effect(name, cs.Step(step))
}

// Ensure is pipeline.Ensure, with the step wrapped.
func (cs Classifiers) Ensure(name string, step pipeline.Step) pipeline.StepNode {
	return pipeline.Ensure(name, cs.Step(step))
}

// Observe is pipeline.Observe, with the step wrapped.
func (cs Classifiers) Observe(name string, step pipeline.Step) pipeline.StepNode {
	return pipeline.Observe(name, cs.Step(step))
}

// classifiedError is an error with the code and details of its class. It
// unwraps, so errors.Is and errors.As find what it wraps.
type classifiedError struct {
	err   error
	class Class
}

func (e *classifiedError) Error() string     { return e.err.Error() }
func (e *classifiedError) Unwrap() error     { return e.err }
func (e *classifiedError) ErrorCode() string { return e.class.Code }
func (e *classifiedError) ErrorDetails() any { return e.class.Details }

// hasCode reports whether err already has a code: a step's own code is more
// precise than a class.
func hasCode(err error) bool {
	var c pipeline.ErrorCoder

	return errors.As(err, &c) && c.ErrorCode() != ""
}

// hostDetails are what an operator is told about a host that a step could
// not reach.
type hostDetails struct {
	Addr string `json:"addr,omitempty"`
	Hint string `json:"hint"`
}

// unreachable classifies a connection that was refused or timed out, and a
// call that ran out of time of its own, as a host that can't be reached.
func unreachable(err error) (Class, bool) {
	hint := "check that the host is up and that its port is open to this host"

	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		d := hostDetails{Hint: hint}
		if op.Addr != nil {
			d.Addr = op.Addr.String()
		}

		return Class{Code: "HOST_UNREACHABLE", Details: d}, true
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return Class{Code: "HOST_UNREACHABLE", Details: hostDetails{Hint: hint}}, true
	}

	return Class{}, false
}

// sessionError stands for the error an SSH library returns for a session that
// broke before its command started: the handshake failed, or the connection
// was lost.
type sessionError struct {
	op  string
	err error
}

func (e *sessionError) Error() string { return e.op + ": " + e.err.Error() }
func (e *sessionError) Unwrap() error { return e.err }

// transport classifies a session that broke before a command started.
func transport(err error) (Class, bool) {
	var s *sessionError
	if !errors.As(err, &s) {
		return Class{}, false
	}

	return Class{Code: "TRANSPORT_FAILED", Details: map[string]string{"op": s.op}}, true
}

// classifiers are the tool's, most precise first.
var classifiers = Classifiers{unreachable, transport}

// restartAll restarts the app on every host, and gives each host that
// failed the class of its error.
func restartAll(cs Classifiers, hosts []string, restart func(context.Context, string) error) pipeline.StepFunc {
	return func(ctx context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems(hosts...)

		for _, host := range hosts {
			items.Add(host, cs.Classify(ctx, restart(ctx, host)), "restarted")
		}

		return items.Err()
	}
}

// newPlan migrates the database and restarts the app on every host, with
// every step's errors classified.
func newPlan(f *fleet) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		classifiers.Effect("migrate", f.migrate()),
		classifiers.Effect("restart", restartAll(classifiers, f.hosts, f.restart)).NoUndo("a restart changes nothing"),
	)
}

// fleet is a stub of what a deploy reaches: each call fails with the error
// given for it, or passes.
type fleet struct {
	hosts               []string
	migrateErr, undoErr error
	restartErrs         map[string]error
}

func (f *fleet) migrate() pipeline.Step {
	return pipeline.StepFuncs{
		Run:  func(context.Context, *pipeline.StepContext) error { return f.migrateErr },
		Undo: func(context.Context, *pipeline.StepContext) error { return f.undoErr },
	}.Step()
}

func (f *fleet) restart(_ context.Context, host string) error {
	return f.restartErrs[host]
}
