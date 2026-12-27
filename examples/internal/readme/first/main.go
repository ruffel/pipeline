// Command first is the README's "A first pipeline": a plan, two steps and a
// run. The README shows this file whole, so a change to one needs the other.
package main

import (
	"context"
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

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(),
		pipeline.WithObservers(plain.New(os.Stdout)))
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
	sc.Info("writing index.html")

	return os.WriteFile("index.html", []byte("<h1>hello</h1>\n"), 0o600)
}
