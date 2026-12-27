package pipelinetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
)

// StepOption configures [RunStep].
type StepOption func(*stepConfig)

type stepConfig struct {
	ctx    context.Context //nolint:containedctx // RunStep's context, set by WithContext.
	parent string
	given  []given
	opts   []pipeline.Option
}

// given is a value a step at path records, or, with none set, only that the
// step is there.
type given struct {
	path, key string
	value     any
	none      bool
}

// Under runs the step inside the groups of parent, such as
// "upgrade/nodes/node1", so its path is parent's plus its own name, as in
// the real plan. The default parent is "test".
func Under(parent string) StepOption {
	return func(c *stepConfig) {
		c.parent = parent
	}
}

// Given has the step at path record value under key before the step under
// test runs, so the step under test can load it. The path must
// be in the same plan as the step under test: it starts with the same group
// as [Under]'s parent. The plan has no step at a path nothing is given for,
// so loading it fails with [pipeline.ErrUnknownPath]; use [Ran]
// for a step that is there but recorded nothing.
func Given(path, key string, value any) StepOption {
	return func(c *stepConfig) {
		c.given = append(c.given, given{path: path, key: key, value: value})
	}
}

// Ran has a step at path run before the step under test and record nothing,
// so loading a record of it reports no value and no error, as it does in a
// real plan for a step that ran without recording the key. Without it, or a [Given],
// the plan has no step at path, and loading from there fails with
// [pipeline.ErrUnknownPath]. The path must fit as Given's does. Giving the
// same path values too is allowed: the step then records them.
func Ran(path string) StepOption {
	return func(c *stepConfig) {
		c.given = append(c.given, given{path: path, none: true})
	}
}

// WithRunOptions passes options to [pipeline.Run], such as
// [pipeline.WithInputs], [pipeline.WithClock] or [pipeline.WithRedactor].
func WithRunOptions(opts ...pipeline.Option) StepOption {
	return func(c *stepConfig) {
		c.opts = append(c.opts, opts...)
	}
}

// WithContext runs the step with ctx instead of the test's context, so a
// test can cancel it.
func WithContext(ctx context.Context) StepOption {
	return func(c *stepConfig) {
		c.ctx = ctx
	}
}

func newStepConfig(tb testing.TB, opts []StepOption) stepConfig {
	tb.Helper()

	cfg := stepConfig{ctx: tb.Context(), parent: "test"}
	for _, o := range opts {
		o(&cfg)
	}

	return cfg
}

// StepRun is what one step did when [RunStep] ran it, or what a rollback
// did to it when [RunUndo] undid it.
type StepRun struct {
	// Path is the step's path.
	Path string
	// Err is the error [pipeline.Run] returned: nil if the step passed or was
	// skipped, and otherwise the step's error in a [pipeline.StepError], so
	// errors.Is and errors.As see the step's own error.
	Err error
	// Journal holds the run, for inspecting what it recorded.
	Journal *pipeline.Journal

	state  *pipeline.State
	events []pipeline.Event
}

// RunStep runs step on its own, as a real run would: Check before Run, with
// its tries, timeout and output limits, against a new memory journal. It
// returns what the step recorded. Steps given with [Given] or [Ran] run
// first, and are left out of what it returns.
//
// It fails tb if the step can't be run at all, such as when its name isn't
// valid; a failure of the step itself is in [StepRun.Err].
func RunStep(tb testing.TB, step pipeline.StepNode, opts ...StepOption) *StepRun {
	tb.Helper()

	cfg := newStepConfig(tb, opts)

	plan, path, err := stepPlan(step, cfg)
	if err != nil {
		tb.Fatalf("pipelinetest: %v", err)
	}

	return runOn(tb, cfg, plan, path, pipeline.MemoryJournal())
}

// runOn runs plan against j and returns what the step at path did.
func runOn(tb testing.TB, cfg stepConfig, plan *pipeline.Plan, path string, j *pipeline.Journal) *StepRun {
	tb.Helper()

	_, runErr := pipeline.Run(cfg.ctx, plan, j, cfg.opts...)

	r, events := replayed(tb, path, runErr, j)

	if r.Element().Status == pipeline.StatusNotReached {
		tb.Fatalf("pipelinetest: %s was not run: %v", path, runErr)
	}

	for _, e := range events {
		if e.Path == path {
			r.events = append(r.events, e)
		}
	}

	return r
}

// replayed returns the step at path as j now has it, with err as its error
// and no events yet, and j's events.
func replayed(tb testing.TB, path string, err error, j *pipeline.Journal) (*StepRun, []pipeline.Event) {
	tb.Helper()

	events, jerr := j.Events()
	if jerr != nil {
		tb.Fatalf("pipelinetest: %v", jerr)
	}

	state, jerr := pipeline.Replay(events)
	if jerr != nil {
		tb.Fatalf("pipelinetest: %v", jerr)
	}

	return &StepRun{Path: path, Err: err, Journal: j, state: state}, events
}

// Element returns where the step stands: its status, reason and error.
func (r *StepRun) Element() pipeline.ElementState {
	return r.state.Element(r.Path)
}

// Events returns the step's own events, in the order they were recorded.
func (r *StepRun) Events() []pipeline.Event {
	return slices.Clone(r.events)
}

// Recorded decodes into v the value the step recorded under key, and
// reports whether there was one.
func (r *StepRun) Recorded(key string, v any) (bool, error) {
	raw, ok := r.state.Value(r.Path, key)
	if !ok {
		return false, nil
	}

	return true, json.Unmarshal(raw, v)
}

// Items returns the step's latest result for each target.
func (r *StepRun) Items() map[string]pipeline.ItemState {
	return r.state.Items(r.Path)
}

// Warnings returns what the step recorded as wrong without failing: with
// RecordWarning, and as items with the status warned.
func (r *StepRun) Warnings() []pipeline.Warning {
	return slices.DeleteFunc(r.state.Warnings(), func(w pipeline.Warning) bool { return w.Path != r.Path })
}

// Messages returns the messages the step recorded with Info and Warn.
func (r *StepRun) Messages() []string {
	var out []string

	for _, e := range r.events {
		if e.Kind == pipeline.EventMessage {
			out = append(out, e.Message)
		}
	}

	return out
}

// Stdout returns the lines the step wrote to its standard output, with long
// lines that were recorded in pieces joined again.
func (r *StepRun) Stdout() []string {
	return r.output("stdout")
}

// Stderr returns the lines the step wrote to its standard error, as Stdout
// does.
func (r *StepRun) Stderr() []string {
	return r.output("stderr")
}

// output gathers each line's pieces and joins them once, so a long line
// split into many pieces costs no more than its length.
func (r *StepRun) output(stream string) []string {
	var lines [][]string

	for _, e := range r.events {
		if e.Kind != pipeline.EventOutput || e.Stream != stream {
			continue
		}

		if e.Continued && len(lines) > 0 {
			lines[len(lines)-1] = append(lines[len(lines)-1], e.Line)

			continue
		}

		lines = append(lines, []string{e.Line})
	}

	if len(lines) == 0 {
		return nil
	}

	out := make([]string, len(lines))

	for i, pieces := range lines {
		out[i] = strings.Join(pieces, "")
	}

	return out
}

// tree is a group of the plan RunStep builds, or a step in it.
type tree struct {
	name     string
	children []*tree
	// A step: the step under test, or one that records given values, which
	// may be none if it was given with Ran.
	step   *pipeline.StepNode
	values []given
}

// stepPlan builds a plan with the given steps first and the step under test
// last, each at its path, and returns it with the step's path.
func stepPlan(step pipeline.StepNode, cfg stepConfig) (*pipeline.Plan, string, error) {
	probe, err := pipeline.NewPlan("probe", step)
	if err != nil {
		return nil, "", err
	}

	path := cfg.parent + "/" + probe.Spec().Children[0].Name
	parts := strings.Split(path, "/")
	root := &tree{name: parts[0]}

	for _, g := range cfg.given {
		gp := strings.Split(g.path, "/")
		if gp[0] != root.name || len(gp) < 2 {
			return nil, "", fmt.Errorf("given path %q is not in the plan %q", g.path, root.name)
		}

		leaf, err := root.place(gp[1:])
		if err != nil {
			return nil, "", fmt.Errorf("given path %q: %w", g.path, err)
		}

		leaf.values = append(leaf.values, g)
	}

	// The step under test goes last at every level, so every given step
	// runs before it.
	leaf, err := root.place(parts[1:])
	if err != nil {
		return nil, "", fmt.Errorf("step path %q: %w", path, err)
	}

	if leaf.values != nil {
		return nil, "", fmt.Errorf("given path %q is the step under test", path)
	}

	leaf.step = &step

	plan, err := pipeline.NewPlan(root.name, root.elements()...)
	if err != nil {
		return nil, "", err
	}

	return plan, path, nil
}

// place finds or makes the node at the path below t, moving each node on the
// way to the end of its group. It refuses a path that runs through a step or
// stops at a group.
func (t *tree) place(path []string) (*tree, error) {
	if t.step != nil || t.values != nil {
		return nil, fmt.Errorf("%q is a step, not a group", t.name)
	}

	i := slices.IndexFunc(t.children, func(c *tree) bool { return c.name == path[0] })

	var c *tree

	if i < 0 {
		c = &tree{name: path[0]}
	} else {
		c = t.children[i]
		t.children = slices.Delete(t.children, i, i+1)
	}

	t.children = append(t.children, c)

	if len(path) == 1 {
		if len(c.children) > 0 {
			return nil, fmt.Errorf("%q is a group, not a step", c.name)
		}

		return c, nil
	}

	return c.place(path[1:])
}

func (t *tree) elements() []pipeline.Element {
	out := make([]pipeline.Element, 0, len(t.children))

	for _, c := range t.children {
		switch {
		case c.step != nil:
			out = append(out, *c.step)
		case c.values != nil:
			// Marked, so that a rollback of the step under test isn't refused
			// for it.
			out = append(out, pipeline.Effect(c.name, record(c.values)).NoUndo("it stands in for the real step"))
		default:
			out = append(out, pipeline.Group(c.name, c.elements()...))
		}
	}

	return out
}

// record is a step that records the given values.
func record(values []given) pipeline.StepFunc {
	return func(_ context.Context, sc *pipeline.StepContext) error {
		errs := make([]error, 0, len(values))

		for _, v := range values {
			if v.none {
				continue
			}

			errs = append(errs, pipeline.Record[any]{Key: v.key}.Store(sc, v.value))
		}

		return errors.Join(errs...)
	}
}
