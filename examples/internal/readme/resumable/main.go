// Command resumable is the README's "Make it resumable": the first pipeline
// with a file journal, and a step that fails on the first attempt.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
)

func main() {
	plan, err := pipeline.NewPlan("publish",
		pipeline.Effect("style.css", pipeline.StepFunc(style)),
		pipeline.Effect("index.html", pipeline.StepFunc(index)),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	j, err := pipeline.OpenJournal("site.jsonl")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	_, err = pipeline.Run(context.Background(), plan, j,
		pipeline.WithObservers(plain.New(os.Stdout)))
	j.Close()

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func style(_ context.Context, sc *pipeline.StepContext) error {
	sc.Info("writing style.css")

	return os.WriteFile("style.css", []byte("h1 { color: teal }\n"), 0o600)
}

func index(_ context.Context, sc *pipeline.StepContext) error {
	if sc.Attempt() == 1 {
		return errors.New("disk full")
	}

	sc.Info("writing index.html")

	return os.WriteFile("index.html", []byte("<h1>hello</h1>\n"), 0o600)
}
