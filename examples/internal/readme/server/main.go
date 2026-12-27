// Command server is the README's "Quickstart: a server", whole.
package main

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/observers/plain"
)

func main() {
	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("build", say("compiling", "testing", "pushing")),
		pipeline.Gate("go-live", pipeline.GateOptions{Prompt: "Send users to it?"}),
		pipeline.Effect("switch", say("draining", "switching")),
	)
	if err != nil {
		log.Fatal(err)
	}

	j, err := pipeline.OpenJournal("deploy.jsonl")
	if err != nil {
		log.Fatal(err)
	}

	log.Fatal(http.ListenAndServe("127.0.0.1:8080", handler(plan, j))) //nolint:gosec // Timeouts are left out for brevity.
}

func handler(plan *pipeline.Plan, j *pipeline.Journal) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /start", func(w http.ResponseWriter, r *http.Request) {
		// The deploy outlives the request that starts it.
		ctx := context.WithoutCancel(r.Context())

		go func() {
			// If it started, how it ended is in the journal. If not, res is nil.
			if res, err := pipeline.Run(ctx, plan, j); res == nil {
				log.Print("not started: ", err)
			}
		}()

		w.WriteHeader(http.StatusAccepted)
	})

	mux.HandleFunc("GET /watch", func(w http.ResponseWriter, r *http.Request) {
		flush := func(context.Context, pipeline.Event) { _ = http.NewResponseController(w).Flush() }

		// Every attempt so far, and then each event as it is written.
		_, _ = j.Follow(r.Context(), pipeline.FollowOptions{KeepFollowing: true},
			plain.New(w), pipeline.ObserverFunc(flush))
	})

	mux.HandleFunc("POST /approve", func(w http.ResponseWriter, r *http.Request) {
		answer(w, j.Approve(r.Context(), "deploy/go-live", "web"))
	})

	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		answer(w, j.RequestStop(r.Context(), pipeline.StopGraceful, "web"))
	})

	// A page on another site could post here from a user's browser.
	return http.NewCrossOriginProtection().Handler(mux)
}

// answer says why the run would not do as it was asked, such as a gate that is
// not waiting.
func answer(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
	}
}

// say stands for real work: it takes a second over each line.
func say(lines ...string) pipeline.StepFunc {
	return func(ctx context.Context, sc *pipeline.StepContext) error {
		for _, line := range lines {
			if err := sc.Sleep(ctx, time.Second); err != nil {
				return err
			}

			sc.Info(line)
		}

		return nil
	}
}
