package standing

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
)

// stand11Account is a stub of work a step may find already in place: an
// account that exists or not. Its step counts the Runs and Undos called.
type stand11Account struct {
	exists      bool
	runs, undos int
}

// step returns the account's step: its Check finds the account, its Run
// makes it, and its Undo removes it. It has a Check only if check is set,
// and an Undo only if undo is.
func (a *stand11Account) step(check, undo bool) pipeline.Step {
	f := pipeline.StepFuncs{
		Run: func(context.Context, *pipeline.StepContext) error {
			a.exists = true
			a.runs++

			return nil
		},
	}

	if undo {
		f.Undo = func(context.Context, *pipeline.StepContext) error {
			a.exists = false
			a.undos++

			return nil
		}
	}

	if check {
		f.Check = func(context.Context, *pipeline.StepContext) (bool, error) {
			return a.exists, nil
		}
	}

	return f.Step()
}

// stand11Before is the recipe as it was: its Check sent a standing step on
// to Run, which then said why, so the step's Run counted as called.
func stand11Before(inner pipeline.Step, stands func(sc *pipeline.StepContext) (string, bool, error)) pipeline.Step {
	return pipeline.WrapWith(inner, pipeline.StepHooks{
		Check: func(ctx context.Context, sc *pipeline.StepContext,
			next func(context.Context, *pipeline.StepContext) (bool, error),
		) (bool, error) {
			_, ok, err := stands(sc)
			if err != nil || ok {
				return false, err
			}

			return next(ctx, sc)
		},
		Run: func(ctx context.Context, sc *pipeline.StepContext, next pipeline.StepFunc) error {
			_, ok, err := stands(sc)
			if err != nil || !ok {
				return errors.Join(err, next(ctx, sc))
			}

			return nil
		},
	})
}

// stand11Wrapper is standing or stand11Before.
type stand11Wrapper func(pipeline.Step, func(*pipeline.StepContext) (string, bool, error)) pipeline.Step

// stand11Run runs plan against j twice, as two attempts that fail to verify,
// and returns the journal's state.
func stand11Run(t *testing.T, plan *pipeline.Plan, j *pipeline.Journal) *pipeline.State {
	t.Helper()

	for range 2 {
		if _, err := pipeline.Run(context.Background(), plan, j); err == nil {
			t.Fatal("an attempt passed; verify should fail")
		}
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	return st
}

// stand11Second reports whether the second attempt in j said the step at
// path was left standing because finalise had begun, and whether it called
// the step's Run.
func stand11Second(t *testing.T, j *pipeline.Journal, path string) (bool, bool) {
	t.Helper()

	said, ran := false, false

	events, err := j.Events()
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range pipeline.SplitAttempts(events)[1] {
		switch {
		case e.Path != path:
		case e.Kind == pipeline.EventMessage:
			said = said ||
				e.Message == "left standing: finalise has begun, and the states name the version it archives"
		case e.Kind == pipeline.EventStepRunning:
			ran = true
		}
	}

	return said, ran
}

// The first attempt's Check finds the account already made, so its Run is
// never called. The second attempt leaves the step standing, and leaves that
// as it was, so a rollback does not remove an account the step never made.
// The recipe as it was called the step's Run on the second attempt, and the
// rollback removed it.
func TestStanding_ARollbackLeavesWorkTheStepFound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		wrap    stand11Wrapper
		removed bool
	}{
		{"standing", standing, false},
		{"before", stand11Before, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			acct := &stand11Account{exists: true}
			n := &node{verifyFails: 2}

			plan, err := pipeline.NewPlan("upgrade",
				pipeline.Ensure("account", tc.wrap(acct.step(true, true), finaliseBegun)),
				pipeline.Effect("finalise", pipeline.StepFunc(n.finalise)).NoUndo("only an archive"),
				pipeline.Observe("verify", pipeline.StepFunc(n.verify)),
			)
			if err != nil {
				t.Fatal(err)
			}

			j := pipeline.MemoryJournal()
			st := stand11Run(t, plan, j)

			if el := st.Element("upgrade/account"); el.RunCalled != tc.removed {
				t.Errorf("the account step is %+v after the second attempt", el)
			}

			if tc.name == "standing" {
				if el := st.Element("upgrade/account"); el.Status != pipeline.StatusSkipped || el.Reason != pipeline.ReasonDone {
					t.Errorf("the standing step is %s (%s), not skipped as done", el.Status, el.Reason)
				}
			}

			if _, err := pipeline.Rollback(context.Background(), plan, j); err != nil {
				t.Fatal(err)
			}

			if acct.runs != 0 {
				t.Errorf("the account step's Run made the account %d times", acct.runs)
			}

			if removed := acct.undos > 0 || !acct.exists; removed != tc.removed {
				t.Errorf("the rollback removed the account: %t, undos %d", removed, acct.undos)
			}
		})
	}
}

// An Irreversible step whose Check found its work done in the first attempt
// is left standing in the second without passing its point of no return,
// so a rollback is not refused. The recipe as it was passed it.
func TestStanding_AnIrreversibleStepStandsWithoutRunning(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		wrap    stand11Wrapper
		refused bool
	}{
		{"standing", standing, false},
		{"before", stand11Before, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			acct := &stand11Account{exists: true}
			n := &node{verifyFails: 2}

			plan, err := pipeline.NewPlan("upgrade",
				pipeline.Effect("account", tc.wrap(acct.step(true, false), finaliseBegun)).Irreversible(),
				pipeline.Effect("finalise", pipeline.StepFunc(n.finalise)).NoUndo("only an archive"),
				pipeline.Observe("verify", pipeline.StepFunc(n.verify)),
			)
			if err != nil {
				t.Fatal(err)
			}

			j := pipeline.MemoryJournal()
			st := stand11Run(t, plan, j)

			if got, want := st.Next().PointOfNoReturn, map[bool]string{true: "upgrade/account"}[tc.refused]; got != want {
				t.Errorf("the point of no return is %q, not %q", got, want)
			}

			_, err = pipeline.Rollback(context.Background(), plan, j)
			if refused := errors.Is(err, pipeline.ErrIrreversible); refused != tc.refused {
				t.Errorf("the rollback returned %v", err)
			}

			if acct.runs != 0 || !acct.exists {
				t.Errorf("the account step ran %d times, and the account exists: %t", acct.runs, acct.exists)
			}
		})
	}
}

// A step without a Check gets no Check from WrapWith, so its Run leaves it
// standing: the step passes, says why, records the attempt, and its Run
// counts as called. That is right when an earlier attempt ran it, and a
// rollback then undoes that attempt's work.
func TestStanding_AStepWithoutACheckStandsInItsRun(t *testing.T) {
	t.Parallel()

	acct := &stand11Account{}
	n := &node{verifyFails: 2}

	if _, ok := standing(acct.step(false, true), finaliseBegun).(pipeline.Checker); ok {
		t.Fatal("standing gave a step without a Check one")
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Ensure("account", standing(acct.step(false, true), finaliseBegun)),
		pipeline.Effect("finalise", pipeline.StepFunc(n.finalise)).NoUndo("only an archive"),
		pipeline.Observe("verify", pipeline.StepFunc(n.verify)),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	st := stand11Run(t, plan, j)

	if acct.runs != 1 {
		t.Errorf("the account step's inner Run was called %d times, not once", acct.runs)
	}

	if el := st.Element("upgrade/account"); el.Status != pipeline.StatusPassed || !el.RunCalled {
		t.Errorf("the account step is %+v, not passed with its Run called", el)
	}

	if got, _ := st.Value("upgrade/account", "standing-since"); string(got) != "2" {
		t.Errorf("standing-since is %s, not attempt 2", got)
	}

	said, _ := stand11Second(t, j, "upgrade/account")

	if !said {
		t.Error("the second attempt did not say why it left the account step standing")
	}

	if _, err := pipeline.Rollback(context.Background(), plan, j); err != nil {
		t.Fatal(err)
	}

	if acct.undos != 1 || acct.exists {
		t.Errorf("the rollback undid the account step %d times, and the account exists: %t", acct.undos, acct.exists)
	}
}

// A step without a Check that is first reached standing counts as run all
// the same, so a rollback calls its Undo on work its Run never did.
func TestStanding_AStepWithoutACheckFirstReachedStandingCountsAsRun(t *testing.T) {
	t.Parallel()

	acct := &stand11Account{exists: true}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Ensure("account", standing(acct.step(false, true), func(*pipeline.StepContext) (string, bool, error) {
			return "it stands from the start", true, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()

	if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
		t.Fatal(err)
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	if el := st.Element("upgrade/account"); acct.runs != 0 || !el.RunCalled {
		t.Errorf("the account step ran %d times and is %+v", acct.runs, el)
	}

	if _, err := pipeline.Rollback(context.Background(), plan, j); err != nil {
		t.Fatal(err)
	}

	if acct.undos != 1 {
		t.Errorf("the rollback undid the account step %d times, not once", acct.undos)
	}
}
