package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"time"

	"github.com/ruffel/pipeline"
)

// controlTimeout is how long a button waits for the run to act on it.
const controlTimeout = 30 * time.Second

//go:embed list.html deploy.html
var files embed.FS

var pages = template.Must(template.ParseFS(files, "*.html"))

// handler serves the pages, and what their buttons ask for.
func handler(d *deploys) http.Handler {
	h := handlers{d}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.list)
	mux.HandleFunc("GET /deploys/{name}", h.page)
	mux.HandleFunc("GET /deploys/{name}/events", h.events)
	mux.HandleFunc("POST /deploys", h.start)
	mux.HandleFunc("POST /deploys/{name}/resume", h.resume)
	mux.HandleFunc("POST /deploys/{name}/approve", h.approve)
	mux.HandleFunc("POST /deploys/{name}/stop", h.stop)

	// A page on another site could post here from the user's browser.
	return http.NewCrossOriginProtection().Handler(mux)
}

type handlers struct{ d *deploys }

func (h handlers) list(w http.ResponseWriter, _ *http.Request) {
	names, err := h.d.names()
	if err != nil {
		fail(w, err)

		return
	}

	_ = pages.ExecuteTemplate(w, "list.html", names)
}

func (h handlers) page(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	if _, err := h.d.journal(name, pipeline.OpenExistingJournal); err != nil {
		fail(w, err)

		return
	}

	_ = pages.ExecuteTemplate(w, "deploy.html", name)
}

func (h handlers) start(w http.ResponseWriter, r *http.Request) {
	in := release{Service: r.FormValue("service"), Version: r.FormValue("version")}

	if err := h.d.start(r.Context(), in); err != nil {
		fail(w, err)

		return
	}

	http.Redirect(w, r, "/deploys/"+in.name(), http.StatusSeeOther)
}

func (h handlers) resume(w http.ResponseWriter, r *http.Request) {
	if err := h.d.resume(r.Context(), r.PathValue("name")); err != nil {
		fail(w, err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h handlers) approve(w http.ResponseWriter, r *http.Request) {
	h.control(w, r, func(ctx context.Context, j *pipeline.Journal) error {
		return j.Approve(ctx, r.FormValue("gate"), "web")
	})
}

func (h handlers) stop(w http.ResponseWriter, r *http.Request) {
	mode := pipeline.StopGraceful
	if r.FormValue("mode") == string(pipeline.StopCancel) {
		mode = pipeline.StopCancel
	}

	h.control(w, r, func(ctx context.Context, j *pipeline.Journal) error {
		return j.RequestStop(ctx, mode, "web")
	})
}

// control asks something of the run in progress on a deploy's journal. It
// answers once the journal has the request, or says why it won't.
func (h handlers) control(w http.ResponseWriter, r *http.Request, ask func(context.Context, *pipeline.Journal) error) {
	j, err := h.d.journal(r.PathValue("name"), pipeline.OpenExistingJournal)
	if err != nil {
		fail(w, err)

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()

	if err := ask(ctx, j); err != nil {
		fail(w, err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// events streams a deploy to a page as server-sent events: where it stands, at
// once, then each event with where it stands after it. The stream stays open
// from one attempt to the next. A browser that loses it asks again, and starts
// from where the deploy then stands.
func (h handlers) events(w http.ResponseWriter, r *http.Request) {
	j, err := h.d.journal(r.PathValue("name"), pipeline.OpenExistingJournal)
	if err != nil {
		fail(w, err)

		return
	}

	st, err := j.State()
	if err != nil {
		fail(w, err)

		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")

	send := func(u update) {
		data, _ := json.Marshal(u) //nolint:errchkjson // Strings, and events that came from JSON.
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		_ = http.NewResponseController(w).Flush()
	}

	// Follow one attempt at a time, on from that state, keeping it up to date
	// with each event. Look again after each: one that could not write its
	// journal ends with no event to say so.
	for err == nil {
		send(update{State: view(st)})

		_, err = j.Follow(r.Context(), pipeline.FollowOptions{After: st.LastSeq, Next: !st.Live},
			pipeline.ObserverFunc(func(_ context.Context, e pipeline.Event) {
				_ = st.Apply(e) // It can only refuse an event out of its order.
				st.Live = e.Kind != pipeline.EventRunFinished

				send(update{Event: &e, State: view(st)})
			}))
		if err == nil || errors.Is(err, pipeline.ErrRunnerGone) {
			st, err = j.State()
		}
	}
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError

	switch {
	case errors.Is(err, errNoDeploy):
		code = http.StatusNotFound
	case errors.Is(err, errClosing):
		code = http.StatusServiceUnavailable
	case errors.Is(err, pipeline.ErrNotRunning), errors.Is(err, pipeline.ErrGateNotWaiting),
		errors.Is(err, pipeline.ErrJournalBusy), errors.Is(err, pipeline.ErrAlreadyComplete):
		code = http.StatusConflict
	}

	http.Error(w, err.Error(), code)
}

// update is one message to a page.
type update struct {
	Event *pipeline.Event `json:"event,omitempty"`
	State stateView       `json:"state"`
}

// stateView is where a deploy stands, as the page draws it.
type stateView struct {
	Situation pipeline.Situation `json:"situation"`
	Live      bool               `json:"live"`
	Steps     []stepView         `json:"steps"`
}

type stepView struct {
	Path    string          `json:"path"`
	Status  pipeline.Status `json:"status"`
	Prompt  string          `json:"prompt,omitempty"`
	Waiting bool            `json:"waiting,omitempty"`
	Error   string          `json:"error,omitempty"`
}

func view(st *pipeline.State) stateView {
	out := stateView{Situation: st.Next().Situation, Live: st.Live, Steps: []stepView{}}

	var add func(n pipeline.NodeSpec)

	add = func(n pipeline.NodeSpec) {
		for _, c := range n.Children {
			add(c)
		}

		if n.Kind == pipeline.KindGroup {
			return
		}

		el := st.Element(n.Path)
		step := stepView{Path: n.Path, Status: el.Status, Prompt: n.Prompt, Waiting: el.Waiting && st.Live}

		if el.Status == pipeline.StatusFailed && el.Error != nil {
			step.Error = el.Error.Message
		}

		out.Steps = append(out.Steps, step)
	}

	if st.Plan != nil {
		add(*st.Plan)
	}

	return out
}
