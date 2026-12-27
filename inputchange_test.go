package pipeline_test

import (
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type hostInput struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type installInputs struct {
	Version  string            `json:"version"`
	Hosts    []hostInput       `json:"hosts"`
	Options  map[string]string `json:"options,omitempty"`
	Password pipeline.Secret   `json:"password"`
}

func twoHosts() installInputs {
	return installInputs{
		Version: "8.2",
		Hosts:   []hostInput{{"node1", "10.0.0.1"}, {"node2", "10.0.0.2"}},
	}
}

// installPlan installs node1, then node2, which fails while fails is set,
// then finishes.
func installPlan(t *testing.T, c *calls, fails *bool) *pipeline.Plan {
	t.Helper()

	return mustPlan(t,
		effect(c, "prepare", nil),
		pipeline.Group("node1", effect(c, "install1", nil)),
		pipeline.Group("node2", effect(c, "check2", fails), effect(c, "install2", nil)),
		effect(c, "finish", nil),
	)
}

// A resume that brings other inputs is refused, and the error says which
// fields differ. The tool that has decided the change is safe accepts it with
// WithNewInputs, and the attempt records what changed.
func TestInputChange_NamedWhenRefusedAndRecordedWhenAccepted(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := installPlan(t, &c, &fails)
	j := pipeline.MemoryJournal()

	in := twoHosts()
	require.Error(t, resumeOn(t, j, plan, pipeline.WithInputs(in)).err)

	in.Hosts[1].Address = "10.0.0.22"
	in.Options = map[string]string{"tls": "on"}
	in.Password = pipeline.NewSecret("hunter2-hunter2")

	err := resumeOn(t, j, plan, pipeline.WithInputs(in)).err
	require.ErrorIs(t, err, pipeline.ErrInputsChanged)
	require.EqualError(t, err, pipeline.ErrInputsChanged.Error()+": /hosts/1/address, /options")

	fails = false
	out := resumeOn(t, j, plan, pipeline.WithInputs(in), pipeline.WithNewInputs())
	require.NoError(t, out.err)

	want := []string{"/hosts/1/address", "/options"}
	assert.Equal(t, want, out.events[0].InputsChanged, "recorded on run.started, as pointers")

	state, err := j.State()
	require.NoError(t, err)
	assert.Equal(t, want, state.Attempts[1].InputsChanged)
	assert.Empty(t, state.Attempts[0].InputsChanged)

	recorded, found, err := pipeline.DecodeInputsOf[installInputs](state)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "10.0.0.22", recorded.Hosts[1].Address)
}

// A tool decides from the open journal whether a change is too late: what
// the latest attempt was given, and which steps have run.
func TestInputChange_TheToolDecidesFromTheOpenJournal(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := installPlan(t, &c, &fails)
	j := pipeline.MemoryJournal()

	require.Error(t, resumeOn(t, j, plan, pipeline.WithInputs(twoHosts())).err)

	state, err := j.State()
	require.NoError(t, err)

	was, found, err := pipeline.DecodeInputsOf[installInputs](state)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, twoHosts().Hosts, was.Hosts)
	assert.True(t, state.Element("p/node1/install1").RunCalled, "too late to change node1's address")
	assert.False(t, state.Element("p/node2/install2").RunCalled, "node2's has not been used")
}

// A secret is never part of the comparison.
func TestInputChange_ASecretIsNotAChange(t *testing.T) {
	t.Parallel()

	var c calls

	fails := true
	plan := installPlan(t, &c, &fails)
	j := pipeline.MemoryJournal()

	in := twoHosts()
	in.Password = pipeline.NewSecret("first-password")
	require.Error(t, resumeOn(t, j, plan, pipeline.WithInputs(in)).err)

	in.Password = pipeline.NewSecret("second-password")
	fails = false
	out := resumeOn(t, j, plan, pipeline.WithInputs(in))
	require.NoError(t, out.err)
	assert.Empty(t, out.events[0].InputsChanged)
}

// In an array a null holds a place, so one more or one fewer is a change,
// and it is named.
func TestInputChange_ATrailingNullElementIsAChange(t *testing.T) {
	t.Parallel()

	type listed struct {
		Items []*int `json:"items"`
	}

	var c calls

	one := 1
	fails := true
	plan := installPlan(t, &c, &fails)
	j := pipeline.MemoryJournal()

	require.Error(t, resumeOn(t, j, plan, pipeline.WithInputs(listed{[]*int{&one}})).err)

	longer := pipeline.WithInputs(listed{[]*int{&one, nil}})
	require.ErrorContains(t, resumeOn(t, j, plan, longer).err, ": /items/1")

	fails = false
	out := resumeOn(t, j, plan, longer, pipeline.WithNewInputs())
	require.NoError(t, out.err)
	assert.Equal(t, []string{"/items/1"}, out.events[0].InputsChanged)
}

// Large numbers are compared as they were written, not rounded.
func TestInputChange_NumbersAreComparedAsWritten(t *testing.T) {
	t.Parallel()

	type sized struct {
		Bytes int64 `json:"bytes"`
	}

	var c calls

	fails := true
	plan := installPlan(t, &c, &fails)
	j := pipeline.MemoryJournal()

	require.Error(t, resumeOn(t, j, plan, pipeline.WithInputs(sized{9007199254740992})).err)
	require.ErrorContains(t, resumeOn(t, j, plan, pipeline.WithInputs(sized{9007199254740993})).err, ": /bytes")
}
