// Command main writes the journals beside it, which the tests read as what a
// release this one has to read left behind. It is built with v0.11.0, the
// oldest release whose journals are promised to be read, not with this
// checkout. To write them again, in an empty module of its own:
//
//	go get github.com/ruffel/pipeline@v0.11.0
//	go run ./main.go <directory>
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ruffel/pipeline"
)

// step records what was there before, as the steps of the tests do, and
// fails if it is told to.
type step struct{ fails bool }

func (s step) Run(_ context.Context, sc *pipeline.StepContext) error {
	if err := sc.Record("previous", path.Base(sc.Path())+"-old"); err != nil {
		return err
	}

	if s.fails {
		return errors.New(path.Base(sc.Path()) + " failed")
	}

	return nil
}

type undoable struct{ step }

func (undoable) Undo(context.Context, *pipeline.StepContext) error { return nil }

func effect(name string) pipeline.StepNode {
	return pipeline.Effect(name, undoable{}).Timeout(time.Minute)
}

func failing(name string) pipeline.StepNode {
	return pipeline.Effect(name, undoable{step{fails: true}}).Timeout(time.Minute)
}

func plain(name string) pipeline.StepNode {
	return pipeline.Effect(name, step{}).Timeout(time.Minute)
}

// attempt is one attempt of a journal: a run or a rollback of a plan.
type attempt struct {
	rollback bool
	plan     []pipeline.Element
	opts     []pipeline.Option
}

func journals() map[string][]attempt {
	change := pipeline.WithPlanChange(pipeline.MatchByPath)

	decide := pipeline.Observe("decide", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		return sc.Record("dc1", []string{"n3", "n1", "n2"})
	}))

	targets := pipeline.Effect("targets", pipeline.StepFunc(func(_ context.Context, sc *pipeline.StepContext) error {
		items := sc.NewItems("n1", "n2", "n3")
		items.AddWith("n1", nil, "ok", map[string]int{"files": 3})
		items.Warn("n2", "slow")
		items.Answered("n3")

		return sc.RecordWarning("n3 has not reported")
	})).Timeout(time.Minute)

	archive := []pipeline.Element{
		effect("archive"),
		plain("edit").NoUndo("the archive's Undo restores the config"),
		plain("notify"),
	}

	return map[string][]attempt{
		// Schema version 1. Attempt 1 ran alter-table while it was marked
		// irreversible, and attempt 2 had it unmarked.
		"marker-dropped.jsonl": {
			{plan: []pipeline.Element{effect("backup"), plain("alter-table").Irreversible(), failing("node1")}},
			{plan: []pipeline.Element{effect("backup"), effect("alter-table"), failing("node1")}},
		},
		// Attempt 1 ran it, attempt 2 had no such step, and attempt 3 had it
		// back, unmarked.
		"path-put-back.jsonl": {
			{plan: []pipeline.Element{effect("backup"), plain("alter-table").Irreversible(), failing("node1")}},
			{plan: []pipeline.Element{effect("backup"), failing("node1")}, opts: []pipeline.Option{change}},
			{plan: []pipeline.Element{effect("backup"), effect("alter-table"), failing("node1")}, opts: []pipeline.Option{change}},
		},
		// A group whose recovery step reset it as it failed.
		"recovered.jsonl": {
			{plan: []pipeline.Element{
				effect("backup"),
				pipeline.Group("node", effect("stop"), failing("install")).RecoverOnFailure(effect("restore")),
			}},
		},
		// Schema version 2: a group that a stop waits for.
		"drain.jsonl": {
			{plan: []pipeline.Element{
				targets,
				pipeline.Group("node", effect("stop"), failing("install"), effect("start")).DrainOnStop(),
			}},
		},
		// Schema version 3: a group in an order decided during the run.
		"order.jsonl": {
			{plan: []pipeline.Element{
				decide,
				pipeline.Group("dc1", failing("n1"), effect("n2"), effect("n3")).OrderFrom("p/decide", "dc1"),
			}},
		},
		// Schema version 4: a rollback that reached a step marked NoUndo, and
		// passed by one that had no Undo and gave no reason.
		"noundo.jsonl": {
			{plan: archive},
			{plan: archive, rollback: true},
		},
	}
}

func write(file string, attempts []attempt) error {
	for _, a := range attempts {
		plan, err := pipeline.NewPlan("p", a.plan...)
		if err != nil {
			return err
		}

		j, err := pipeline.OpenJournal(file)
		if err != nil {
			return err
		}

		if a.rollback {
			_, err = pipeline.Rollback(context.Background(), plan, j, a.opts...)
		} else {
			_, err = pipeline.Run(context.Background(), plan, j, a.opts...)
		}

		fmt.Println(filepath.Base(file), err)

		if err := j.Close(); err != nil {
			return err
		}
	}

	// Where a journal was written is nobody's business.
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	data = regexp.MustCompile(`"pid":\d+`).ReplaceAll(data, []byte(`"pid":4242`))
	data = regexp.MustCompile(`"host":"[^"]*"`).ReplaceAll(data, []byte(`"host":"builder"`))

	return os.WriteFile(file, data, 0o600)
}

func main() {
	for name, attempts := range journals() {
		if err := write(filepath.Join(os.Args[1], name), attempts); err != nil {
			panic(err)
		}
	}
}
