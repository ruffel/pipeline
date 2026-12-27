package pipeline_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruffel/pipeline"
)

// A Record names a recorded value and its type once. The step at its path
// stores it, any step loads it, and a status command reads it from the
// journal's state.
func ExampleRecord() {
	// archive is where the backup step put its archive: declared once, with
	// its type, and used by the step that stores it, the step that reads it
	// and the status command.
	archive := pipeline.Record[string]{Step: "upgrade/backup", Key: "archive"}

	var refused error

	backup := func(_ context.Context, sc *pipeline.StepContext) error {
		return archive.Store(sc, "/var/backups/upgrade.tar")
	}

	restore := func(_ context.Context, sc *pipeline.StepContext) error {
		path, found, err := archive.Load(sc)
		if err != nil {
			return err
		}

		if !found {
			return errors.New("no backup was recorded")
		}

		sc.Info("restoring from " + path)

		// Only the backup step stores the archive.
		refused = archive.Store(sc, "/tmp/other.tar")

		return nil
	}

	plan, err := pipeline.NewPlan("upgrade",
		pipeline.Effect("backup", pipeline.StepFunc(backup)),
		pipeline.Effect("restore", pipeline.StepFunc(restore)),
	)
	if err != nil {
		fmt.Println(err)

		return
	}

	j := pipeline.MemoryJournal()

	if _, err := pipeline.Run(context.Background(), plan, j, shown()...); err != nil {
		fmt.Println(err)

		return
	}

	// A status command reads it from the state, as from Inspect.
	state, err := j.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	path, found, err := archive.FromState(state)
	fmt.Println(path, found, err)
	fmt.Println(refused)

	// Output:
	// ▶ upgrade
	//   ✓ backup
	//     │ restore: [INFO] restoring from /var/backups/upgrade.tar
	//   ✓ restore
	// ✓ upgrade passed
	// /var/backups/upgrade.tar true <nil>
	// pipeline: only the record's step stores it: "archive" belongs to upgrade/backup, not upgrade/restore
}

// A Record with no Step is private: each step that uses it has its own
// value, at its own path. Here a step records how far it got, and carries
// on from there on the next attempt.
func ExampleRecord_private() {
	copied := pipeline.Record[int]{Key: "copied"}
	failOnce := true

	copyFiles := func(_ context.Context, sc *pipeline.StepContext) error {
		done, _, err := copied.Load(sc)
		if err != nil {
			return err
		}

		for i := done; i < 3; i++ {
			sc.Info(fmt.Sprintf("copying file %d", i))

			if err := copied.Store(sc, i+1); err != nil {
				return err
			}

			if failOnce && i == 1 {
				failOnce = false

				return errors.New("disk full")
			}
		}

		return nil
	}

	plan, err := pipeline.NewPlan("sync", pipeline.Effect("copy", pipeline.StepFunc(copyFiles)))
	if err != nil {
		fmt.Println(err)

		return
	}

	j := pipeline.MemoryJournal()

	for range 2 {
		_, err = pipeline.Run(context.Background(), plan, j, shown()...)
		fmt.Println("error:", err)
	}

	// Output:
	// ▶ sync
	//     │ copy: [INFO] copying file 0
	//     │ copy: [INFO] copying file 1
	//   ✗ copy — disk full
	// ✗ sync failed — sync/copy: disk full
	// error: sync/copy: disk full
	// ▶ sync
	//   ↻ resuming after attempt 1, which failed
	//     │ copy: [INFO] copying file 2
	//   ✓ copy
	// ✓ sync passed
	// error: <nil>
}

// InputsOf reads the run's inputs as their own type, given by value or by
// pointer, and DecodeInputsOf reads back what the journal recorded of them,
// as a tool does to resume.
func ExampleInputsOf() {
	type inputs struct {
		Edition  string          `json:"edition"`
		Password pipeline.Secret `json:"password"`
	}

	activate := func(_ context.Context, sc *pipeline.StepContext) error {
		in, ok := pipeline.InputsOf[inputs](sc)
		if !ok {
			return errors.New("the run was given no inputs")
		}

		// The inputs themselves: the Secret holds its value.
		fmt.Println(in.Edition, in.Password.Reveal() != "")

		return nil
	}

	plan, err := pipeline.NewPlan("install", pipeline.Effect("activate", pipeline.StepFunc(activate)))
	if err != nil {
		fmt.Println(err)

		return
	}

	j := pipeline.MemoryJournal()
	given := &inputs{Edition: "standard", Password: pipeline.NewSecret("hunter2-secret")}

	if _, err := pipeline.Run(context.Background(), plan, j, pipeline.WithInputs(given)); err != nil {
		fmt.Println(err)

		return
	}

	state, err := j.State()
	if err != nil {
		fmt.Println(err)

		return
	}

	// What the journal recorded: the Secret is never stored.
	in, found, err := pipeline.DecodeInputsOf[inputs](state)
	fmt.Println(in.Edition, in.Password.Reveal() == "", found, err)

	// Output:
	// standard true
	// standard true true <nil>
}
