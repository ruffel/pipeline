package pipeline_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// version is what a step found before it changed anything.
type version struct {
	Major int    `json:"major"`
	Tag   string `json:"tag"`
}

// Store, StoreOnce and Load round-trip a value through the journal, typed,
// in one real run: the first StoreOnce records, the second finds it there,
// and Store replaces it.
func TestRecord_StoresAndLoadsInARun(t *testing.T) {
	t.Parallel()

	prior := pipeline.Record[version]{Step: "test/install", Key: "prior"}

	var (
		firsts  []bool
		loaded  version
		missing bool
	)

	r := pipelinetest.RunStep(t, pipeline.Effect("install", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		_, found, err := prior.Load(sc)
		if err != nil {
			return err
		}

		missing = !found

		for _, tag := range []string{"7.0", "7.1"} {
			recorded, err := prior.StoreOnce(sc, version{Major: 7, Tag: tag})
			if err != nil {
				return err
			}

			firsts = append(firsts, recorded)
		}

		if loaded, _, err = prior.Load(sc); err != nil {
			return err
		}

		return prior.Store(sc, version{Major: 8, Tag: "8.0"})
	})))

	require.NoError(t, r.Err)
	assert.True(t, missing, "nothing is recorded before the step records it")
	assert.Equal(t, []bool{true, false}, firsts, "StoreOnce keeps the first value")
	assert.Equal(t, version{Major: 7, Tag: "7.0"}, loaded)

	var stored version

	found, err := r.Recorded("prior", &stored)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, version{Major: 8, Tag: "8.0"}, stored, "Store replaces it")
}

// A Record with a Step is read by any step, by that path.
func TestRecord_LoadsAnotherStepsValue(t *testing.T) {
	t.Parallel()

	archive := pipeline.Record[string]{Step: "test/backup", Key: "archive"}

	var got string

	r := pipelinetest.RunStep(t, pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		v, found, err := archive.Load(sc)
		if err != nil {
			return err
		}

		if !found {
			return errors.New("no backup was recorded")
		}

		got = v

		return nil
	})),

		pipelinetest.Given("test/backup", "archive", "/var/backups/upgrade.tar"))

	require.NoError(t, r.Err)
	assert.Equal(t, "/var/backups/upgrade.tar", got)
}

// A Step the plan does not have is an error, and the
// key is never read as not recorded yet.
func TestRecord_LoadRefusesAnUnknownStep(t *testing.T) {
	t.Parallel()

	archive := pipeline.Record[string]{Step: "test/bakcup", Key: "archive"}

	r := pipelinetest.RunStep(t, pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		_, _, err := archive.Load(sc)

		return err
	})))

	require.ErrorIs(t, r.Err, pipeline.ErrUnknownPath)
}

// Only the step at a Record's path stores it. Another step's Store and
// StoreOnce are refused, and record nothing.
func TestRecord_RefusesAStepThatDoesNotOwnIt(t *testing.T) {
	t.Parallel()

	archive := pipeline.Record[string]{Step: "test/backup", Key: "archive"}

	var storeErr, onceErr error

	r := pipelinetest.RunStep(t, pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		storeErr = archive.Store(sc, "/tmp/elsewhere.tar")

		var recorded bool

		recorded, onceErr = archive.StoreOnce(sc, "/tmp/elsewhere.tar")
		if recorded {
			return errors.New("StoreOnce recorded")
		}

		return nil
	})),

		pipelinetest.Ran("test/backup"))

	require.NoError(t, r.Err)
	require.ErrorIs(t, storeErr, pipeline.ErrNotOwner)
	require.ErrorIs(t, onceErr, pipeline.ErrNotOwner)
	require.ErrorContains(t, storeErr, `"archive" belongs to test/backup, not test/restore`)
	assert.Empty(t, kinds(r.Events(), pipeline.EventValue), "nothing was recorded")
}

// A Record with no Step is each step's own: two steps that use it store
// and load their own values, at their own paths.
func TestRecord_PrivateIsEachStepsOwn(t *testing.T) {
	t.Parallel()

	done := pipeline.Record[int]{Key: "done"}

	count := func(n int) pipeline.StepFunc {
		return func(_ context.Context, sc *pipeline.StepContext) error {
			before, found, err := done.Load(sc)
			if err != nil {
				return err
			}

			if found {
				return errors.New("found a value before storing one")
			}

			return done.Store(sc, before+n)
		}
	}

	j := pipeline.MemoryJournal()
	_, err := pipeline.Run(t.Context(), mustPlan(t,
		pipeline.Effect("a", count(1)),
		pipeline.Effect("b", count(2)),
	), j)
	require.NoError(t, err)

	state := stateOf(t, j)

	for path, want := range map[string]int{"p/a": 1, "p/b": 2} {
		got, found, err := pipeline.Record[int]{Step: path, Key: "done"}.Load(state)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, want, got, path)
	}

	_, _, err = done.Load(state)
	require.ErrorContains(t, err, "has no step", "a private Record has no one path in a state")
}

// Load reads a Record from a replayed journal, as a status command
// does: a value recorded, a step that recorded nothing, and a mistyped
// path.
func TestRecord_LoadFromState(t *testing.T) {
	t.Parallel()

	archive := pipeline.Record[string]{Step: "p/backup", Key: "archive"}

	j := pipeline.MemoryJournal()
	_, err := pipeline.Run(t.Context(), mustPlan(t,
		pipeline.Effect("backup", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			return archive.Store(sc, "/var/backups/upgrade.tar")
		})),

		pipeline.Effect("quiet", pipeline.StepFunc(nothing)),
	), j)
	require.NoError(t, err)

	state := stateOf(t, j)

	got, found, err := archive.Load(state)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "/var/backups/upgrade.tar", got)

	got, found, err = pipeline.Record[string]{Step: "p/quiet", Key: "archive"}.Load(state)
	require.NoError(t, err)
	assert.False(t, found, "a step of the plan that recorded nothing")
	assert.Empty(t, got)

	_, _, err = pipeline.Record[string]{Step: "p/bakcup", Key: "archive"}.Load(state)
	require.ErrorIs(t, err, pipeline.ErrUnknownPath)

	_, _, err = pipeline.Record[string]{Step: "p", Key: "archive"}.Load(state)
	require.ErrorIs(t, err, pipeline.ErrUnknownPath, "a group records nothing")
}

// A state with no attempt has no plan to hold a path to, so Load finds
// nothing there and no error.
func TestRecord_LoadFromStateOfAnEmptyJournal(t *testing.T) {
	t.Parallel()

	got, found, err := pipeline.Record[string]{Step: "p/backup", Key: "archive"}.Load(stateOf(t, pipeline.MemoryJournal()))
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, got)
}

// A value that does not decode into the Record's type is an error, from
// a step and from a state, and comes back as the zero value.
func TestRecord_DecodeMismatch(t *testing.T) {
	t.Parallel()

	wrong := pipeline.Record[version]{Step: "test/backup", Key: "archive"}

	var (
		loaded  version
		found   bool
		loadErr error
	)

	r := pipelinetest.RunStep(t, pipeline.Effect("restore", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		loaded, found, loadErr = wrong.Load(sc)

		return nil
	})),

		pipelinetest.Given("test/backup", "archive", "/var/backups/upgrade.tar"))

	require.NoError(t, r.Err)
	require.ErrorContains(t, loadErr, `decode recorded test/backup "archive"`)
	assert.True(t, found, "there was a value")
	assert.Zero(t, loaded)

	state, err := r.Journal.State()
	require.NoError(t, err)

	got, found, err := wrong.Load(state)
	require.ErrorContains(t, err, `decode recorded test/backup "archive"`)
	assert.True(t, found)
	assert.Zero(t, got)
}

// Store refuses what Record refuses: here, a value that holds an input
// secret.
func TestRecord_StoreRefusesASecret(t *testing.T) {
	t.Parallel()

	token := pipeline.Record[string]{Key: "token"}

	r := pipelinetest.RunStep(t, pipeline.Effect("login", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		return token.Store(sc, "bearer hunter2-secret")
	})),

		pipelinetest.WithRunOptions(pipeline.WithInputs(struct {
			Password pipeline.Secret `json:"password"`
		}{pipeline.NewSecret("hunter2-secret")})))

	require.ErrorIs(t, r.Err, pipeline.ErrSecretRecorded)
}

// A Record with no key is refused before anything is read or written.
func TestRecord_RefusesAnEmptyKey(t *testing.T) {
	t.Parallel()

	empty := pipeline.Record[string]{Step: "test/backup"}

	var errs []error

	r := pipelinetest.RunStep(t, pipeline.Effect("backup", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		_, _, err := empty.Load(sc)
		errs = append(errs, err, empty.Store(sc, "x"))
		_, err = empty.StoreOnce(sc, "x")
		errs = append(errs, err)

		return nil
	})))

	require.NoError(t, r.Err)

	_, _, err := empty.Load(stateOf(t, r.Journal))
	errs = append(errs, err)

	for _, err := range errs {
		require.ErrorContains(t, err, "record key is empty")
	}
}

// A zero StepContext refuses as a returned step's does, whatever the
// Record's Step.
func TestRecord_ZeroStepContext(t *testing.T) {
	t.Parallel()

	var sc pipeline.StepContext

	owned := pipeline.Record[string]{Step: "p/a", Key: "k"}

	_, _, err := owned.Load(&sc)
	require.ErrorIs(t, err, pipeline.ErrStepReturned)
	require.ErrorIs(t, owned.Store(&sc, "v"), pipeline.ErrStepReturned)

	_, err = pipeline.Record[string]{Key: "k"}.StoreOnce(&sc, "v")
	require.ErrorIs(t, err, pipeline.ErrStepReturned)
}

// deployInputs are a run's inputs, given by value or by pointer.
type deployInputs struct {
	Edition  string          `json:"edition"`
	Password pipeline.Secret `json:"password"`
}

// InputsOf returns the inputs as given, Secret and all, whether the run was
// given a value or a pointer to one, and reports false for none or another
// type.
func TestInputsOf(t *testing.T) {
	t.Parallel()

	given := deployInputs{Edition: "standard", Password: pipeline.NewSecret("hunter2-secret")}

	for name, tc := range map[string]struct {
		inputs any
		want   deployInputs
		ok     bool
	}{
		"value":        {inputs: given, want: given, ok: true},
		"pointer":      {inputs: &given, want: given, ok: true},
		"nil pointer":  {inputs: (*deployInputs)(nil)},
		"none":         {},
		"another type": {inputs: map[string]string{"edition": "standard"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				got deployInputs
				ok  bool
			)

			var opts []pipelinetest.StepOption
			if tc.inputs != nil {
				opts = append(opts, pipelinetest.WithRunOptions(pipeline.WithInputs(tc.inputs)))
			}

			r := pipelinetest.RunStep(t, pipeline.Effect("deploy", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
				got, ok = pipeline.InputsOf[deployInputs](sc)

				return nil
			})),

				opts...)

			require.NoError(t, r.Err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want.Password.Reveal(), got.Password.Reveal(), "the secret holds its value")
		})
	}
}

// A step asking for the pointer type gets exactly what it was given, as a
// type assertion would.
func TestInputsOf_PointerType(t *testing.T) {
	t.Parallel()

	given := &deployInputs{Edition: "standard"}

	var got *deployInputs

	r := pipelinetest.RunStep(t, pipeline.Effect("deploy", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		got, _ = pipeline.InputsOf[*deployInputs](sc)

		return nil
	})),

		pipelinetest.WithRunOptions(pipeline.WithInputs(given)))

	require.NoError(t, r.Err)
	assert.Same(t, given, got)
}

// DecodeInputsOf decodes what the latest attempt recorded, with every
// Secret empty, reports false for a run with no inputs, and returns the
// zero value with an error for inputs of another shape.
func TestDecodeInputsOf(t *testing.T) {
	t.Parallel()

	j := pipeline.MemoryJournal()
	_, err := pipeline.Run(t.Context(), mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(nothing))), j,
		pipeline.WithInputs(&deployInputs{Edition: "standard", Password: pipeline.NewSecret("hunter2-secret")}))
	require.NoError(t, err)

	got, found, err := pipeline.DecodeInputsOf[deployInputs](stateOf(t, j))
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "standard", got.Edition)
	assert.Empty(t, got.Password.Reveal(), "a Secret is never stored")

	ptr, found, err := pipeline.DecodeInputsOf[*deployInputs](stateOf(t, j))
	require.NoError(t, err)
	assert.True(t, found)
	require.NotNil(t, ptr)
	assert.Equal(t, "standard", ptr.Edition)

	wrong, found, err := pipeline.DecodeInputsOf[[]string](stateOf(t, j))
	require.ErrorContains(t, err, "decode inputs")
	assert.True(t, found)
	assert.Nil(t, wrong)

	none, found, err := pipeline.DecodeInputsOf[deployInputs](stateOf(t, pipeline.MemoryJournal()))
	require.NoError(t, err)
	assert.False(t, found)
	assert.Zero(t, none)
}

// toolContext is a tool's own step context, around the library's.
type toolContext struct {
	*pipeline.StepContext

	host string
}

// One Record reads the same value wherever it is read from, and a tool's own
// step context can be given to it as it is.
func TestRecord_LoadIsTheSameFromEveryReader(t *testing.T) {
	t.Parallel()

	type inputs struct{ Version string }

	var (
		version = pipeline.Record[string]{Step: "p/detect", Key: "version"}
		values  = map[string]string{}
		given   = map[string]string{}
	)

	load := func(name string, from pipeline.RecordReader) {
		v, found, err := version.Load(from)
		require.NoError(t, err, name)
		require.True(t, found, name)

		values[name] = v
	}

	plan := mustPlan(t,
		pipeline.Effect("detect", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			return version.Store(toolContext{StepContext: sc, host: "node1"}, "8.2")
		})),
		pipeline.Observe("verify", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
			load("step", sc)
			load("embedder", toolContext{StepContext: sc})

			for name, from := range map[string]pipeline.InputsReader{"step": sc, "embedder": toolContext{StepContext: sc}} {
				in, _ := pipeline.InputsOf[inputs](from)
				given[name] = in.Version
			}

			return nil
		})).SkipWhen(func(c *pipeline.SkipContext) (string, bool) {
			load("condition", c)

			in, _ := pipeline.InputsOf[inputs](c)
			given["condition"] = in.Version

			return "", false
		}),
	)

	j := pipeline.MemoryJournal()
	require.NoError(t, resumeOn(t, j, plan, pipeline.WithInputs(inputs{Version: "8.3"})).err)

	st, err := j.State()
	require.NoError(t, err)
	load("state", st)

	assert.Equal(t, map[string]string{"step": "8.2", "embedder": "8.2", "condition": "8.2", "state": "8.2"}, values)
	assert.Equal(t, map[string]string{"step": "8.3", "embedder": "8.3", "condition": "8.3"}, given)
}
