// Package standing is the reference's "A step left standing": a wrapper that
// keeps an Ensure or Effect step from running once a later step has started,
// and records it as done with its earlier work left standing. The host is a
// stub; the code the reference shows is real.
package standing

import (
	"context"
	"errors"

	"github.com/ruffel/pipeline"
)

// standingSince is the attempt a step was first left standing in. It has no
// Step, so each step that stands has its own.
var standingSince = pipeline.Record[int]{Key: "standing-since"}

// standing wraps inner so that, once stands says so, it does not run. Its
// Check says why, records the attempt it first stood in, and finds the work
// done, so the step is recorded as done with its earlier work left as it
// is: its Run is not called, and whether an earlier attempt called it stays
// as that attempt left it. Until then, inner runs as it is. An error from
// stands fails the step, which then does nothing.
//
// WrapWith adds no Check, so a step without one is left standing by its Run
// instead, which does the same and returns nil: the step passes, and its
// Run counts as called.
func standing(inner pipeline.Step, stands func(sc *pipeline.StepContext) (why string, ok bool, err error)) pipeline.Step {
	stand := func(sc *pipeline.StepContext, why string) error {
		sc.Info("left standing: " + why)

		_, err := standingSince.StoreOnce(sc, sc.Attempt())

		return err
	}

	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			why, ok, err := stands(sc)
			if err != nil {
				return false, err
			}

			if !ok {
				return next(ctx, sc)
			}

			return true, stand(sc, why) // Done, so Run is not called.
		},
		Run: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			why, ok, err := stands(sc)
			if err != nil {
				return err
			}

			if !ok {
				return next(ctx, sc)
			}

			return stand(sc, why)
		},
	})
}

// finaliseBegun leaves a step standing once an earlier attempt has reached
// finalise, which archives the previous version.
func finaliseBegun(sc *pipeline.StepContext) (string, bool, error) {
	if sc.Prior("deploy/finalise").Status == pipeline.StatusNotReached {
		return "", false, nil
	}

	return "finalise has begun, and the settings name the version it archives", true, nil
}

// newPlan applies the host's settings, finalises the deploy and verifies it.
// The config step runs on every attempt until finalise has begun.
func newPlan(h *host) (*pipeline.Plan, error) {
	return pipeline.NewPlan("deploy",
		pipeline.Ensure("config", standing(h.config(), finaliseBegun)),
		pipeline.Effect("finalise", pipeline.StepFunc(h.finalise)),
		pipeline.Observe("verify", pipeline.StepFunc(h.verify)),
	)
}

// archived is the version that finalise archived.
var archived = pipeline.Record[string]{Step: "deploy/finalise", Key: "archived"}

// archivedBefore leaves a step standing once finalise has recorded the
// version it archived, in any attempt, a forced one included.
func archivedBefore(sc *pipeline.StepContext) (string, bool, error) {
	version, ok, err := archived.Load(sc)
	if err != nil || !ok {
		return "", false, err
	}

	return "finalise has archived " + version + ", which the settings name", true, nil
}

// host is a stub of the system the plan deploys to. Its settings name the
// previous version, so the config step fails once finalise has archived it.
type host struct {
	archived    bool
	applied     int
	verifyFails int
}

// errArchived is what the config step, run after finalise, fails with.
var errArchived = errors.New("the settings name the previous version, which is archived")

func (h *host) config() pipeline.Step {
	return pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			if h.archived {
				return errArchived
			}

			h.applied++

			return nil
		},
		Check: func(context.Context, *pipeline.StepContext) (bool, error) {
			if h.archived {
				return false, errArchived
			}

			return false, nil
		},
	}.Step()
}

func (h *host) finalise(_ context.Context, sc *pipeline.StepContext) error {
	if err := archived.Store(sc, "v1.4.2"); err != nil {
		return err
	}

	h.archived = true

	return nil
}

func (h *host) verify(context.Context, *pipeline.StepContext) error {
	if h.verifyFails > 0 {
		h.verifyFails--

		return errors.New("the new version is not serving yet")
	}

	return nil
}
