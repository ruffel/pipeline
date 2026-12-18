package classify

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/ruffel/invoke"
	"github.com/ruffel/pipeline"
)

// classifyRefused is a dial to addr that was refused.
func classifyRefused(addr string) error {
	ip, _ := net.ResolveTCPAddr("tcp", addr)

	return &net.OpError{Op: "dial", Net: "tcp", Addr: ip, Err: errors.New("connection refused")}
}

// classifyCodedError is an error with a code of its own.
type classifyCodedError struct{}

func (classifyCodedError) Error() string     { return "disk full" }
func (classifyCodedError) ErrorCode() string { return "DISK_FULL" }

// classifyRun runs f's plan on a new journal, and returns the state it
// left and the run's error.
func classifyRun(t *testing.T, f *fleet) (*pipeline.State, error) {
	t.Helper()

	plan, err := newPlan(f)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	_, runErr := pipeline.Run(context.Background(), plan, j)

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	return st, runErr
}

// A step's error that a classifier recognises is recorded with the class's
// code and details, and still matches what it wraps.
func TestClassify_AStepsErrorGetsItsClass(t *testing.T) {
	t.Parallel()

	st, runErr := classifyRun(t, &fleet{migrateErr: classifyRefused("10.0.0.7:5432")})

	info := st.Element("deploy/migrate").Error
	if info == nil || info.Code != "NODE_UNREACHABLE" {
		t.Fatalf("the migrate step's error is %+v, not NODE_UNREACHABLE", info)
	}

	var d nodeDetails
	if err := info.Details.Decode(&d); err != nil || d.Addr != "10.0.0.7:5432" || d.Hint == "" {
		t.Errorf("the details are %s (%v), not the address and a hint", info.Details, err)
	}

	if _, ok := errors.AsType[*net.OpError](runErr); !ok {
		t.Errorf("errors.As found no *net.OpError in %v", runErr)
	}
}

// The first classifier that recognises an error decides.
func TestClassify_ABrokenSessionIsATransportFailure(t *testing.T) {
	t.Parallel()

	err := &invoke.TransportError{Op: "session", Err: errors.New("ssh: handshake failed")}

	st, _ := classifyRun(t, &fleet{migrateErr: err})

	if got := st.Element("deploy/migrate").Error.Code; got != "TRANSPORT_FAILED" {
		t.Errorf("the code is %q, not TRANSPORT_FAILED", got)
	}
}

// An error with a code of its own keeps it, and one no classifier
// recognises is recorded with no code.
func TestClassify_OwnCodesAndUnknownErrorsAreLeftAlone(t *testing.T) {
	t.Parallel()

	st, _ := classifyRun(t, &fleet{migrateErr: classifyCodedError{}})
	if got := st.Element("deploy/migrate").Error.Code; got != "DISK_FULL" {
		t.Errorf("the code is %q, not the error's own DISK_FULL", got)
	}

	st, _ = classifyRun(t, &fleet{migrateErr: errors.New("syntax error at line 3")})
	if got := st.Element("deploy/migrate").Error.Code; got != "" {
		t.Errorf("an error no classifier knows has the code %q", got)
	}
}

// Each failed host is classified, and the step fails with the first one's
// code.
func TestClassify_FailedItemsGetTheirClass(t *testing.T) {
	t.Parallel()

	f := &fleet{
		hosts:       []string{"web1", "web2"},
		restartErrs: map[string]error{"web2": classifyRefused("10.0.0.12:22")},
	}

	st, _ := classifyRun(t, f)

	items := st.Items("deploy/restart")
	if items["web1"].Status != pipeline.ItemPassed {
		t.Errorf("web1 is %s, not passed", items["web1"].Status)
	}

	if info := items["web2"].Error; info == nil || info.Code != "NODE_UNREACHABLE" {
		t.Errorf("web2's error is %+v, not NODE_UNREACHABLE", info)
	}

	if got := st.Element("deploy/restart").Error.Code; got != "NODE_UNREACHABLE" {
		t.Errorf("the step's code is %q, not web2's", got)
	}
}

// An Undo's error is classified too.
func TestClassify_AnUndosErrorGetsItsClass(t *testing.T) {
	t.Parallel()

	f := &fleet{undoErr: classifyRefused("10.0.0.7:5432")}

	plan, err := newPlan(f)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	if _, err := pipeline.Run(context.Background(), plan, j); err != nil {
		t.Fatal(err)
	}

	if _, err := pipeline.Rollback(context.Background(), plan, j); err == nil {
		t.Fatal("the rollback passed; the migrate step's Undo fails")
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	if info := st.Element("deploy/migrate").UndoError; info == nil || info.Code != "NODE_UNREACHABLE" {
		t.Errorf("the Undo's error is %+v, not NODE_UNREACHABLE", info)
	}
}

// The step's own Timeout is recorded as a timeout, not as a node that can't
// be reached, though the step returns context.DeadlineExceeded.
func TestClassify_TheStepsOwnTimeoutIsNotClassified(t *testing.T) {
	t.Parallel()

	slow := pipeline.StepFunc(func(ctx context.Context, _ *pipeline.StepContext) error {
		<-ctx.Done()

		return ctx.Err()
	})

	plan, err := pipeline.NewPlan("deploy", classifiers.Effect("slow", slow).Timeout(10*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	if _, err := pipeline.Run(context.Background(), plan, j); err == nil {
		t.Fatal("the run passed; the step times out")
	}

	st, err := j.State()
	if err != nil {
		t.Fatal(err)
	}

	info := st.Element("deploy/slow").Error
	if info == nil || info.Kind != pipeline.ErrorTimeout || info.Code != "" {
		t.Errorf("the step's error is %+v, not a timeout with no code", info)
	}
}
