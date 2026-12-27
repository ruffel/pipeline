//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noPoll would hold a follower up for an hour each time it waited, if a
// journal's own Follow polled.
func noPoll(opts pipeline.FollowOptions) pipeline.FollowOptions {
	opts.Poll = time.Hour

	return opts
}

// followed is what a Follow in the background returned.
type followed struct {
	state *pipeline.State
	err   error
}

// followOn follows j in the background.
func followOn(ctx context.Context, j *pipeline.Journal, opts pipeline.FollowOptions, obs ...pipeline.Observer) <-chan followed {
	done := make(chan followed, 1)

	go func() {
		st, err := j.Follow(ctx, noPoll(opts), obs...)
		done <- followed{st, err}
	}()

	return done
}

func (r *recorder) waitFor(t *testing.T, n int) {
	t.Helper()

	require.Eventually(t, func() bool { return len(r.all()) >= n }, 10*time.Second, time.Millisecond)
}

func result(t *testing.T, done <-chan followed) followed {
	t.Helper()

	select {
	case out := <-done:
		return out
	case <-time.After(10 * time.Second):
		t.Fatal("Follow did not return")

		return followed{}
	}
}

func TestJournalFollow_ReplaysAFinishedAttempt(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st, err := j.Follow(t.Context(), noPoll(pipeline.FollowOptions{}))
			require.NoError(t, err)
			assert.Empty(t, st.Attempts, "nothing has run, and nothing is running")

			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", chatty("hello")), pipeline.Effect("b", fail("boom"))))
			require.Error(t, lr.wait(t).err)

			rec := &recorder{}
			st, err = j.Follow(t.Context(), noPoll(pipeline.FollowOptions{}), rec)
			require.NoError(t, err)
			assert.Equal(t, lr.rec.all(), rec.all(), "a viewer gets exactly what the run's observers got")

			want, err := j.State()
			require.NoError(t, err)
			assert.Equal(t, want, st)
			assert.False(t, st.Live, "the journal is open, but no attempt is in progress")

			late := &recorder{}
			_, err = j.Follow(t.Context(), noPoll(pipeline.FollowOptions{After: rec.all()[2].Seq}), late)
			require.NoError(t, err)
			assert.Equal(t, rec.all()[3:], late.all())
		})
	}
}

// Every viewer of an attempt sees all of it, whenever it joins, and returns
// when the attempt ends, though the journal stays open.
func TestJournalFollow_ManyViewersOfARunningAttempt(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			next := make(chan struct{})
			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", pipeline.StepFunc(
				func(_ context.Context, s *pipeline.StepContext) error {
					for i := range 200 {
						if i%50 == 0 {
							<-next
						}

						_, _ = fmt.Fprintln(s.Stdout(), "line", i)
					}

					return nil
				}))))
			waitFor(t, lr.rec, pipeline.EventStepRunning)

			const each, stages = 5, 4

			recs := make([]*recorder, 0, each*stages)
			dones := make([]<-chan followed, 0, each*stages)

			for range stages {
				for range each {
					rec := &recorder{}
					recs = append(recs, rec)
					dones = append(dones, followOn(t.Context(), j, pipeline.FollowOptions{}, rec))
				}

				next <- struct{}{}
			}

			require.NoError(t, lr.wait(t).err)

			for i, done := range dones {
				out := result(t, done)
				require.NoError(t, out.err)
				assert.Equal(t, lr.rec.all(), recs[i].all(), "viewer %d", i)
				assert.Equal(t, pipeline.SituationFinished, out.state.Next().Situation)
			}
		})
	}
}

// The journal is free by the time a viewer sees that the attempt has
// finished, however long the run's own observers take over it.
func TestJournalFollow_TheNextAttemptCanStartOnceAViewerSeesTheEnd(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plan := mustPlan(t, pipeline.Effect("a", ok()))
			slow := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
				if e.Kind == pipeline.EventRunFinished {
					time.Sleep(20 * time.Millisecond)
				}
			})

			finished := make(chan struct{}, 1)
			viewer := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
				if e.Kind == pipeline.EventRunFinished {
					finished <- struct{}{}
				}
			})

			ctx, cancel := context.WithCancel(t.Context())
			done := followOn(ctx, j, pipeline.FollowOptions{KeepFollowing: true}, viewer)

			for range 5 {
				go func() { _, _ = pipeline.Run(ctx, plan, j, pipeline.Force(), pipeline.WithObservers(slow)) }()

				<-finished

				st, err := j.State()
				require.NoError(t, err)
				require.False(t, st.Live)
			}

			_, err := pipeline.Run(t.Context(), plan, j, pipeline.Force())
			require.NoError(t, err)

			cancel()
			require.ErrorIs(t, result(t, done).err, context.Canceled)
		})
	}
}

// The run doesn't wait for a viewer, and nor does another viewer.
func TestJournalFollow_ASlowViewerHoldsNothingUp(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stuck, release := make(chan struct{}), make(chan struct{})

			var once sync.Once

			slow := &recorder{}
			blocked := pipeline.ObserverFunc(func(context.Context, pipeline.Event) {
				once.Do(func() { close(stuck) })
				<-release
			})

			slowDone := followOn(t.Context(), j, pipeline.FollowOptions{Next: true}, blocked, slow)
			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", chatty("hello")), pipeline.Gate("go", pipeline.GateOptions{})))

			<-stuck

			waitFor(t, lr.rec, pipeline.EventGateWaiting)

			quick := &recorder{}
			quickDone := followOn(t.Context(), j, pipeline.FollowOptions{}, quick)

			quick.waitFor(t, len(lr.rec.all()))
			require.NoError(t, j.Approve(t.Context(), "p/go", "alice"))
			require.NoError(t, lr.wait(t).err)
			require.NoError(t, result(t, quickDone).err)
			assert.Empty(t, slow.all())

			close(release)
			require.NoError(t, result(t, slowDone).err)
			assert.Equal(t, lr.rec.all(), slow.all())
		})
	}
}

func TestJournalFollow_NextWaitsForAnAttemptAndReturnsAtItsEnd(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plan := mustPlan(t, pipeline.Effect("a", ok()))
			require.NoError(t, startOn(t, j, plan).wait(t).err)

			before, err := j.State()
			require.NoError(t, err)

			rec := &recorder{}
			done := followOn(t.Context(), j, pipeline.FollowOptions{Next: true, After: before.LastSeq}, rec)

			select {
			case out := <-done:
				t.Fatalf("Follow returned %v before the attempt it waits for", out.err)
			case <-time.After(20 * time.Millisecond):
			}

			second := startOn(t, j, plan, pipeline.Force())
			require.NoError(t, second.wait(t).err)
			require.NoError(t, startOn(t, j, plan, pipeline.Force()).wait(t).err)

			require.NoError(t, result(t, done).err)
			assert.Equal(t, second.rec.all(), rec.all(), "the attempt it waited for, and no other")
		})
	}
}

func TestJournalFollow_LifecycleHistoryThenEverythingLive(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, startOn(t, j, mustPlan(t, pipeline.Effect("a", chatty("old")))).wait(t).err)

			rec := &recorder{}
			ctx, cancel := context.WithCancel(t.Context())
			done := followOn(ctx, j, pipeline.FollowOptions{KeepFollowing: true, History: pipeline.HistoryLifecycle}, rec)

			require.Eventually(t, func() bool {
				return len(kinds(rec.all(), pipeline.EventRunFinished)) == 1
			}, 10*time.Second, time.Millisecond)

			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", chatty("new"))), pipeline.Force())
			require.NoError(t, lr.wait(t).err)

			require.Eventually(t, func() bool {
				return len(kinds(rec.all(), pipeline.EventRunFinished)) == 2
			}, 10*time.Second, time.Millisecond)

			output := kinds(rec.all(), pipeline.EventOutput)
			require.Len(t, output, 1)
			assert.Equal(t, "new", output[0].Line)

			cancel()

			out := result(t, done)
			require.ErrorIs(t, out.err, context.Canceled)

			want, err := j.State()
			require.NoError(t, err)
			assert.Equal(t, want, out.state)
		})
	}
}

// A viewer waiting for another attempt is told when there can be none.
func TestJournalFollow_ErrJournalClosed(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]pipeline.FollowOptions{
		"keep following": {KeepFollowing: true},
		"next":           {Next: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			for name, j := range eachJournal(t) {
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					done := followOn(t.Context(), j, opts, &recorder{})

					time.Sleep(5 * time.Millisecond)
					require.NoError(t, j.Close())
					require.Equal(t, pipeline.ErrJournalClosed, result(t, done).err)
					require.Equal(t, pipeline.ErrJournalClosed, result(t, followOn(t.Context(), j, opts)).err, "closed already")
				})
			}
		})
	}
}

// A closed journal can still be read to its end.
func TestJournalFollow_AFinishedAttemptOnAClosedJournal(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", ok())))
			require.NoError(t, lr.wait(t).err)
			require.NoError(t, j.Close())

			rec := &recorder{}
			require.NoError(t, result(t, followOn(t.Context(), j, pipeline.FollowOptions{}, rec)).err)
			assert.Equal(t, lr.rec.all(), rec.all())
		})
	}
}

// The journal stops taking writes part-way: the attempt ends, and will never
// record that it did.
func TestJournalFollow_ErrRunnerGone(t *testing.T) {
	t.Parallel()

	for name, j := range eachJournal(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			running, release := make(chan struct{}), make(chan struct{})

			hooked(j, func(e pipeline.Event) error {
				if e.Kind == pipeline.EventStepFinished {
					return errors.New("disk full")
				}

				return nil
			})

			lr := startOn(t, j, mustPlan(t, pipeline.Effect("a", blocking(running, release))))
			<-running

			rec := &recorder{}
			done := followOn(t.Context(), j, pipeline.FollowOptions{}, rec)

			rec.waitFor(t, 3)
			close(release)
			require.Error(t, lr.wait(t).err)
			require.Equal(t, pipeline.ErrRunnerGone, result(t, done).err)
			assert.Equal(t, lr.rec.all(), rec.all())
		})
	}
}

func TestJournalFollow_Refusals(t *testing.T) {
	t.Parallel()

	for name, j := range map[string]*pipeline.Journal{"nil": nil, "zero": {}} {
		st, err := j.Follow(t.Context(), pipeline.FollowOptions{})
		require.Error(t, err, name)
		require.NotNil(t, st, name)
	}

	_, err := pipeline.MemoryJournal().Follow(t.Context(), pipeline.FollowOptions{Next: true, KeepFollowing: true})
	require.ErrorContains(t, err, "can't be used together")

	path := journalPath(t)
	j, err := pipeline.OpenJournal(path)
	require.NoError(t, err)
	require.NoError(t, startOn(t, j, mustPlan(t, pipeline.Effect("a", ok()))).wait(t).err)
	require.NoError(t, os.Remove(path))

	_, err = j.Follow(t.Context(), noPoll(pipeline.FollowOptions{}))
	require.ErrorIs(t, err, fs.ErrNotExist, "the file was deleted under the run")
	require.NoError(t, j.Close())
}

// An observer that panics on the attempt's run.finished has the run write a
// warning after it, while the attempt still holds the journal. A follower is
// given the run.finished only once it has let go, all the same.
func TestJournalFollow_AWarningAfterTheEndIsNotTheEnd(t *testing.T) {
	t.Parallel()

	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("apply", chatty("one")))
	require.NoError(t, err)

	j := pipeline.MemoryJournal()

	panics := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventRunFinished {
			panic("no more")
		}
	})
	// The attempt can't end while this holds it on the warning.
	slow := pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
		if e.Kind == pipeline.EventMessage {
			time.Sleep(50 * time.Millisecond)
		}
	})

	live := make(chan bool, 1)

	go func() {
		_, _ = j.Follow(t.Context(), pipeline.FollowOptions{Next: true}, pipeline.ObserverFunc(
			func(_ context.Context, e pipeline.Event) {
				if e.Kind != pipeline.EventRunFinished {
					return
				}

				st, err := j.State()
				live <- err != nil || st.Live
			}))
	}()

	_, err = pipeline.Run(t.Context(), plan, j, pipeline.WithObservers(panics, slow))
	require.NoError(t, err)
	assert.False(t, <-live, "the follower was told of the end of an attempt that still held the journal")
}
