package main

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ruffel/pipeline"
)

// A viewer that is watching before the deploy starts sees it wait, and sees it
// finish once it is approved.
func TestHandler_StartsWatchesAndApproves(t *testing.T) {
	t.Parallel()

	srv := serve(t)
	lines := watch(t, srv)

	if got := post(t, srv, "/approve"); got != http.StatusConflict {
		t.Errorf("approving before the deploy started answered %d", got)
	}

	post(t, srv, "/start")
	await(t, lines, "go-live — Send users to it?")

	if got := post(t, srv, "/approve"); got != http.StatusOK {
		t.Errorf("approving the waiting gate answered %d", got)
	}

	await(t, lines, "deploy passed")
}

// A deploy that was stopped is resumed by starting it again.
func TestHandler_StopsAndResumes(t *testing.T) {
	t.Parallel()

	srv := serve(t)
	lines := watch(t, srv)

	post(t, srv, "/start")
	await(t, lines, "go-live — Send users to it?")

	if got := post(t, srv, "/stop"); got != http.StatusOK {
		t.Errorf("stopping the deploy answered %d", got)
	}

	await(t, lines, "deploy stopped")
	post(t, srv, "/start")
	await(t, lines, "resuming after attempt 1")
}

// serve serves the README's plan, with steps that take no time.
func serve(t *testing.T) *httptest.Server {
	t.Helper()

	plan, err := pipeline.NewPlan("deploy",
		pipeline.Effect("build", say()),
		pipeline.Gate("go-live", pipeline.GateOptions{Prompt: "Send users to it?"}),
		pipeline.Effect("switch", say()),
	)
	if err != nil {
		t.Fatal(err)
	}

	j := pipeline.MemoryJournal()
	srv := httptest.NewServer(handler(plan, j))

	t.Cleanup(func() {
		_ = j.RequestStop(t.Context(), pipeline.StopCancel, "the test")

		srv.CloseClientConnections()
		srv.Close()
	})

	return srv
}

// watch returns the lines that GET /watch sends. The first arrives with the
// deploy's first event, so it asks in the background.
func watch(t *testing.T, srv *httptest.Server) <-chan string {
	t.Helper()

	lines := make(chan string)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/watch", nil)
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		defer close(lines)

		res, err := srv.Client().Do(req)
		if err != nil {
			return
		}

		defer func() { _ = res.Body.Close() }()

		for sc := bufio.NewScanner(res.Body); sc.Scan(); {
			select {
			case lines <- sc.Text():
			case <-t.Context().Done():
				return
			}
		}
	}()

	return lines
}

func await(t *testing.T, lines <-chan string, want string) {
	t.Helper()

	for line := range lines {
		if strings.Contains(line, want) {
			return
		}
	}

	t.Fatalf("the stream ended without %q", want)
}

func post(t *testing.T, srv *httptest.Server, path string) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = res.Body.Close()

	return res.StatusCode
}
