package inputs

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
)

var hosts = []string{"10.0.0.7:22", "10.0.0.8:22"}

// A run records the inputs, and a resume reads them back, all but the
// password, which is the one given now.
func TestInstall_ResumeReadsTheInputsBack(t *testing.T) {
	t.Parallel()

	journal := filepath.Join(t.TempDir(), "install.jsonl")

	if err := Install(t.Context(), journal, hosts, "hunter22"); err != nil {
		t.Fatal(err)
	}

	in, found, err := load(journal, pipeline.NewSecret("again"))
	if err != nil || !found {
		t.Fatalf("load: found %v, %v", found, err)
	}

	if !slices.Equal(in.Hosts, hosts) || in.Edition != "standard" || in.Password.Reveal() != "again" {
		t.Errorf("load returned %+v, password %q", in, in.Password.Reveal())
	}

	err = Install(t.Context(), journal, nil, "hunter22")
	if !errors.Is(err, pipeline.ErrAlreadyComplete) {
		t.Errorf("a second Install returned %v, want ErrAlreadyComplete", err)
	}
}

// A resume carries on from where a failed attempt stopped, with the inputs
// the journal recorded: it does only what is left, and passes.
func TestInstall_ResumesAFailedAttempt(t *testing.T) {
	t.Parallel()

	journal := filepath.Join(t.TempDir(), "install.jsonl")

	// The deploys pass, and activate fails on the wrong password.
	if err := Install(t.Context(), journal, hosts, "wrong"); err == nil {
		t.Fatal("the first Install passed; activate should have failed")
	}

	// The resume reads the hosts back, so it is given none, and a password
	// the licence server takes.
	if err := Install(t.Context(), journal, nil, "hunter22"); err != nil {
		t.Fatalf("the resume failed: %v", err)
	}

	events, st, err := pipeline.ReadEvents(journal)
	if err != nil {
		t.Fatal(err)
	}

	if n := len(st.Attempts); n != 2 || st.Attempts[1].Outcome != pipeline.OutcomePassed {
		t.Fatalf("%d attempts, last %+v; want 2, the second passed", n, st.Attempts[n-1])
	}

	// Each deploy ran once, in the first attempt, and activate in both.
	ran := map[string]int{}

	for _, e := range events {
		if e.Kind == pipeline.EventStepRunning {
			ran[e.Path]++
		}
	}

	want := map[string]int{"install/node1": 1, "install/node2": 1, "install/activate": 2}
	if !maps.Equal(ran, want) {
		t.Errorf("Run was called %v times, want %v", ran, want)
	}
}

// The edition can be corrected until activate has been called, and not after.
// A change of hosts is left for Run to refuse.
func TestResumeOptions_AcceptAChangeNothingHasUsed(t *testing.T) {
	t.Parallel()

	in := inputs{Hosts: hosts, Edition: "standard", Password: pipeline.NewSecret("wrong")}
	j := pipeline.MemoryJournal()

	attempt := func(in inputs, opts ...pipeline.Option) error {
		plan, err := newPlan(in)
		if err != nil {
			t.Fatal(err)
		}

		ours, err := resumeOptions(j, in)
		if err != nil {
			return err
		}

		_, err = pipeline.Run(t.Context(), plan, j, append(ours, opts...)...)

		return err
	}

	// The first attempt stops before activate.
	if err := attempt(in, pipeline.WithStopAfter("install/node2")); !errors.Is(err, pipeline.ErrStopped) {
		t.Fatalf("first attempt: %v, want a stop", err)
	}

	moved := in
	moved.Hosts = []string{hosts[0], "10.0.0.9:22"}

	if err := attempt(moved); !errors.Is(err, pipeline.ErrInputsChanged) {
		t.Errorf("a change of hosts: %v, want ErrInputsChanged", err)
	}

	// Nothing has used the edition, so it can change. The password is wrong,
	// so activate fails, having been called with it.
	in.Edition = "enterprise"

	if err := attempt(in); err == nil || errors.Is(err, pipeline.ErrInputsChanged) {
		t.Fatalf("a new edition: %v, want activate's failure", err)
	}

	in.Edition, in.Password = "standard", pipeline.NewSecret("hunter22")

	if err := attempt(in); err == nil || !strings.Contains(err.Error(), "activated already") {
		t.Errorf("another edition: %v, want the tool's refusal", err)
	}

	in.Edition = "enterprise"

	if err := attempt(in); err != nil {
		t.Error(err)
	}
}

// As the README warns, a host is not a valid name.
func TestNewPlan_RefusesAHostAsAName(t *testing.T) {
	t.Parallel()

	if _, err := pipeline.NewPlan("install", pipeline.Effect(hosts[0], deploy{hosts[0]})); err == nil {
		t.Error("NewPlan accepted a step named after a host and port")
	}
}
