package pipeline_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file created while the gate waits approves it, as whoever its first
// line names, and is removed.
func TestFileApprover_ApprovesWhenTheFileAppears(t *testing.T) {
	t.Parallel()

	flag := filepath.Join(t.TempDir(), "continue")
	create := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventGateWaiting {
			assert.NoError(t, os.WriteFile(flag, []byte("alice\nanything else\n"), 0o600))
		}
	})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{pipeline.FileApprover(flag, 1)}}),
		pipeline.Effect("after", ok()),
	), pipeline.WithObservers(create))

	require.NoError(t, out.err)

	released := kinds(out.events, pipeline.EventGateReleased)
	require.Len(t, released, 1)
	assert.Equal(t, "file", released[0].By)
	assert.Equal(t, "alice", released[0].Who)
	assert.NoFileExists(t, flag)
}

// A file already there approves the gate as soon as it waits; one file
// approves one gate.
func TestFileApprover_AFileAlreadyThereApprovesOneGate(t *testing.T) {
	t.Parallel()

	flag := filepath.Join(t.TempDir(), "continue")
	require.NoError(t, os.WriteFile(flag, nil, 0o600))

	approver := pipeline.FileApprover(flag, 0)
	second := make(chan struct{})

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Gate("first", pipeline.GateOptions{Approvers: []pipeline.Approver{approver}}),
		pipeline.Gate("second", pipeline.GateOptions{Approvers: []pipeline.Approver{approver, never(second)}}),
	), pipeline.WithObservers(pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventGateWaiting && e.Path == "p/second" {
			assert.NoFileExists(t, flag, "the first gate took the file")
			assert.NoError(t, os.WriteFile(flag, []byte("bob"), 0o600))
		}
	})))

	require.NoError(t, out.err)

	released := kinds(out.events, pipeline.EventGateReleased)
	require.Len(t, released, 2)
	assert.Equal(t, "p/first", released[0].Path)
	assert.Empty(t, released[0].Who, "an empty file names nobody")
	assert.Equal(t, "p/second", released[1].Path)
	assert.Equal(t, "bob", released[1].Who)
}

// The stdin approver is named for what released a gate, without reading
// anything: reading starts only once a gate asks.
func TestStdinApprover_IsNamedStdin(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "stdin", pipeline.StdinApprover().Name())
}

// Only yes approves, and anything else asks again. Who approved isn't
// recorded, as nothing on the reader says.
func TestLineApprover_AsksUntilYes(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	a := pipeline.LineApprover(strings.NewReader("no\n\nyess\r\n  Y \r\nleft\n"), &out)

	who, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/go", Prompt: "Upgrade?"})
	require.NoError(t, err)
	assert.Empty(t, who)
	assert.Equal(t, "line", a.Name())
	assert.Equal(t, strings.Repeat("Type yes to approve p/go: ", 4), out.String())
}

// The end of the reader withdraws, now and at every later gate, as does a
// reader that fails. A line too long to be an answer is not one.
func TestLineApprover_Withdraws(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		r    io.Reader
		want error
	}{
		"at the end":      {strings.NewReader("no\n"), io.EOF},
		"after a no":      {strings.NewReader("no"), io.EOF},
		"after long line": {strings.NewReader("yes" + strings.Repeat(" ", 8<<10) + "\n"), io.EOF},
		"on a read error": {io.MultiReader(strings.NewReader("ye"), iotestErr{}), errRead},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a := pipeline.LineApprover(tc.r, io.Discard)

			_, err := a.Wait(t.Context(), pipeline.GateInfo{Path: "p/go"})
			require.ErrorIs(t, err, tc.want)

			_, err = a.Wait(t.Context(), pipeline.GateInfo{Path: "p/later"})
			require.ErrorIs(t, err, tc.want)
		})
	}
}

var errRead = errors.New("read failed")

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, errRead }

// A gate answered from a reader leaves the rest of it to whoever reads it
// next: nothing past the answer's line is taken, and no read is left
// waiting once Run returns.
func TestLineApprover_LeavesTheRestOfTheInput(t *testing.T) {
	t.Parallel()

	r, w := io.Pipe()

	t.Cleanup(func() { _ = r.Close() })

	// A pipe's write returns once all of it has been read, so this one
	// returns only once the test has read what the gate left.
	wrote := make(chan error, 1)

	go func() {
		_, err := io.WriteString(w, "no\nyes\nafter\n")
		wrote <- err
	}()

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{pipeline.LineApprover(r, io.Discard)}}),
		pipeline.Effect("after", ok()),
	))
	require.NoError(t, out.err)

	released := kinds(out.events, pipeline.EventGateReleased)
	require.Len(t, released, 1)
	assert.Equal(t, "line", released[0].By)

	br := bufio.NewReader(r)

	line, err := br.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "after\n", line, "the line after the answer is left")
	require.NoError(t, <-wrote)

	// Nothing is reading r any more, so all of a later write is the
	// caller's.
	go func() {
		_, err := io.WriteString(w, "later\n")
		wrote <- err
	}()

	line, err = br.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "later\n", line)
	require.NoError(t, <-wrote)
}

// A gate released some other way ends the approver's read of a pipe, so
// what is written to it afterwards is all left for whoever reads it next.
func TestLineApprover_LetsGoOfAPipeWhenTheGateIsReleased(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	returned := make(chan struct{})
	line := pipeline.LineApprover(r, io.Discard)
	watched := approver{name: "line", wait: func(ctx context.Context, g pipeline.GateInfo) (string, error) {
		defer close(returned)

		return line.Wait(ctx, g)
	}}
	later := approver{name: "later", wait: func(ctx context.Context, _ pipeline.GateInfo) (string, error) {
		select {
		case <-time.After(20 * time.Millisecond):
			return "bob", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}

	out := runPlan(t, t.Context(), mustPlan(t,
		pipeline.Gate("go", pipeline.GateOptions{Approvers: []pipeline.Approver{watched, later}}),
	))
	require.NoError(t, out.err)
	assert.Equal(t, "later", kinds(out.events, pipeline.EventGateReleased)[0].By)

	<-returned

	_, err = io.WriteString(w, "next\n")
	require.NoError(t, err)

	got, err := bufio.NewReader(r).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "next\n", got)

	// The deadline that ended the read is cleared.
	_, err = io.WriteString(w, "x")
	require.NoError(t, err)

	n, err := r.Read(make([]byte, 1))
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}
