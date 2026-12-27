//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// olderJournal copies a journal that v0.11.0 wrote, the oldest release whose
// journals are promised to be read, into the test's own directory. The
// program that wrote it is beside it, in testdata/v0.11.0.
func olderJournal(t *testing.T, name string) string {
	t.Helper()

	//nolint:gosec // A fixture in this package's own testdata.
	data, err := os.ReadFile(filepath.Join("testdata", "v0.11.0", name))
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), name)
	//nolint:gosec // A file in the test's own temp dir.
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

// openOlder opens the copy of the journal name for a test to go on with.
func openOlder(t *testing.T, name string) *pipeline.Journal {
	t.Helper()

	j, err := pipeline.OpenExistingJournal(olderJournal(t, name))
	require.NoError(t, err)

	t.Cleanup(func() { _ = j.Close() })

	return j
}

// older is the plan the journals of v0.11.0 have, as a build with this
// release has it.
func older(c *calls, name string) pipeline.StepNode {
	return bounded(pipeline.Effect(name, undoable{c: c, name: name}))
}

// stands says where each element of the journal's plan is, in plan order.
func stands(t *testing.T, st *pipeline.State) []string {
	t.Helper()

	var out []string

	var walk func(n *pipeline.NodeSpec)

	walk = func(n *pipeline.NodeSpec) {
		out = append(out, n.Path+" "+string(st.Element(n.Path).Status))

		for i := range n.Children {
			walk(&n.Children[i])
		}

		if n.OnFailure != nil {
			walk(n.OnFailure)
		}
	}

	require.NotNil(t, st.Plan)
	walk(st.Plan)

	return out
}

// One journal of each schema version reads as v0.11.0 read it: these are the
// lines its DescribeState had for them.
func TestReplay_AJournalOfAnOlderReleaseReadsAsItDid(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]struct {
		versions []string
		stands   []string
	}{
		"marker-dropped.jsonl": {
			versions: []string{`{"v":1,`},
			stands:   []string{"p failed", "p/backup skipped", "p/alter-table skipped", "p/node1 failed"},
		},
		"recovered.jsonl": {
			versions: []string{`{"v":1,`},
			stands: []string{
				"p failed", "p/backup passed",
				"p/node failed", "p/node/stop not-reached", "p/node/install not-reached", "p/node/restore passed",
			},
		},
		"drain.jsonl": {
			versions: []string{`{"v":2,`},
			stands: []string{
				"p failed", "p/targets passed",
				"p/node failed", "p/node/stop passed", "p/node/install failed", "p/node/start not-reached",
			},
		},
		"order.jsonl": {
			versions: []string{`{"v":3,`},
			stands: []string{
				"p failed", "p/decide passed",
				"p/dc1 failed", "p/dc1/n1 failed", "p/dc1/n2 not-reached", "p/dc1/n3 passed",
			},
		},
		"noundo.jsonl": {
			versions: []string{`{"v":1,`, `{"v":4,`},
			stands:   []string{"p started", "p/archive not-reached", "p/edit not-reached", "p/notify passed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := olderJournal(t, name)

			raw, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
			require.NoError(t, err)

			for _, v := range want.versions {
				assert.Contains(t, string(raw), v, "the journal is of the version it is here for")
			}

			st, err := pipeline.Inspect(path)
			require.NoError(t, err)
			assert.Equal(t, want.stands, stands(t, st))
		})
	}
}

// What a step recorded about its targets is there too. v0.11.0 could
// mark a target answered, which is still one with no result.
func TestReplay_AnOlderJournalHasItsTargetsAndWarnings(t *testing.T) {
	t.Parallel()

	st, err := pipeline.Inspect(olderJournal(t, "drain.jsonl"))
	require.NoError(t, err)

	assert.Equal(t, map[string]pipeline.ItemStatus{
		"n1": pipeline.ItemPassed, "n2": pipeline.ItemWarned, "n3": pipeline.ItemPending,
	}, items10Statuses(st.Items("p/targets")))
	assert.NotEmpty(t, st.Warnings())
}

// A run started by v0.11.0 is resumed: what passed is skipped, what did not
// is done, and what the new attempt writes is of this release's version, in
// the same file.
func TestRun_ResumesAnOlderJournal(t *testing.T) {
	t.Parallel()

	t.Run("drain", func(t *testing.T) {
		t.Parallel()

		var c calls

		j := openOlder(t, "drain.jsonl")
		out := resumeOn(t, j, mustPlan(t,
			older(&c, "targets"),
			pipeline.Group("node", older(&c, "stop"), older(&c, "install"), older(&c, "start")).DrainOnStop(),
		))
		require.NoError(t, out.err)

		assert.Zero(t, c.get("targets")+c.get("stop"), "done by the older release")
		assert.Equal(t, 1, c.get("install"))
		assert.Equal(t, 1, c.get("start"))

		for _, e := range out.events {
			assert.Equal(t, pipeline.SchemaVersion, e.V)
		}

		assert.Len(t, stateOf(t, j).Attempts, 2)
	})

	t.Run("order", func(t *testing.T) {
		t.Parallel()

		d := &datacenter{order: names("n1", "n2", "n3")}

		j := openOlder(t, "order.jsonl")
		require.NoError(t, resumeOn(t, j, mustPlan(t, d.decide(), d.dc("p/decide", "n1", "n2", "n3"))).err)

		assert.Equal(t, []string{"n1", "n2"}, d.took(), "n3 ran first, and the journal's order goes on")
		assert.Equal(t, []string{"n3", "n1", "n2"}, stateOf(t, j).Order("p/dc1"))
	})
}

// A group with RecoverOnFailure has another shape than any this release can
// build, so a run part way through such a plan is not resumed by accident.
// WithPlanChange accepts it, as it does any change.
func TestRun_AnOlderJournalWithARecoveringGroupIsAChangedPlan(t *testing.T) {
	t.Parallel()

	var c calls

	plan := mustPlan(t,
		older(&c, "backup"),
		pipeline.Group("node", older(&c, "stop"), older(&c, "install")).OnFailure(older(&c, "restore")),
	)

	j := openOlder(t, "recovered.jsonl")
	require.ErrorIs(t, resumeOn(t, j, plan).err, pipeline.ErrPlanChanged)
	assert.Zero(t, c.get("stop"))

	require.NoError(t, resumeOn(t, j, plan, pipeline.WithPlanChange()).err)
	assert.Zero(t, c.get("backup"))
	assert.Equal(t, 1, c.get("stop"), "the recovery had put it back")
	assert.Equal(t, 1, c.get("install"))
}

// v0.11.0 passed by a step with no Undo that gave no reason, and left it
// done. A rollback of its journal is now refused until the plan has one, and
// the journal takes a build that adds it.
func TestRollback_AnOlderJournalNeedsTheMarkItsPlanLacked(t *testing.T) {
	t.Parallel()

	var c calls

	plan := func(notify pipeline.StepNode) *pipeline.Plan {
		return mustPlan(t,
			older(&c, "archive"),
			pipeline.Effect("edit", counted(&c, "edit", nil)).NoUndo("the archive's Undo restores the config"),
			notify,
		)
	}
	notify := pipeline.Effect("notify", counted(&c, "notify", nil))

	j := openOlder(t, "noundo.jsonl")
	require.ErrorIs(t, resumeRollback(t, j, plan(notify)).err, pipeline.ErrNoUndo)

	require.NoError(t, resumeRollback(t, j, plan(notify.NoUndo("a message can't be unsent"))).err)
	assert.Equal(t, pipeline.StatusNotReached, stateOf(t, j).Element("p/notify").Status)
	assert.Zero(t, c.get("undo archive"), "v0.11.0 had undone it")
}

// Each attempt's run.started has its plan, markers and all, so the point of
// no return is read from the journal, whatever the latest plan says.
func TestRollback_AnOlderJournalKeepsItsPointOfNoReturn(t *testing.T) {
	t.Parallel()

	for name, attempts := range map[string]int{
		// Attempt 1 ran alter-table, marked. Attempt 2 had it unmarked.
		"marker-dropped.jsonl": 2,
		// Attempt 1 ran it, attempt 2 had no such step, attempt 3 had it
		// back, unmarked.
		"path-put-back.jsonl": 3,
	} {
		t.Run(strings.TrimSuffix(name, ".jsonl"), func(t *testing.T) {
			t.Parallel()

			var c calls

			fails := true
			path := olderJournal(t, name)

			before, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
			require.NoError(t, err)

			state, err := pipeline.Inspect(path)
			require.NoError(t, err)
			require.Len(t, state.Attempts, attempts)
			require.False(t, state.Plan.Children[1].Irreversible, "the latest plan has no marker")
			assert.Equal(t, "p/alter-table", state.Next().PointOfNoReturn)

			j, err := pipeline.OpenJournal(path)
			require.NoError(t, err)

			refusesAt(t, &c, j, laterPlan(t, &c, &fails, true))
			require.NoError(t, j.Close())

			after, err := os.ReadFile(path) //nolint:gosec // A file in the test's own temp dir.
			require.NoError(t, err)
			assert.True(t, bytes.Equal(before, after), "the refusal leaves the journal as it was")
		})
	}
}
