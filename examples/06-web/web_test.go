//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ruffel/pipeline"
)

// noWait is a clock whose waits are over at once.
type noWait struct{}

func (noWait) Now() time.Time { return time.Now() }

func (noWait) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Now()

	return ch
}

// site is a server on the deploys in dir, as a browser sees it.
type site struct {
	*httptest.Server

	d *deploys
}

func open(t *testing.T, dir string) site {
	t.Helper()

	d, err := openDeploys(dir, pipeline.WithClock(noWait{}))
	if err != nil {
		t.Fatal(err)
	}

	s := site{httptest.NewServer(handler(d)), d}

	t.Cleanup(func() { s.shutDown(t) })

	return s
}

func (s site) shutDown(t *testing.T) {
	t.Helper()

	s.CloseClientConnections()
	s.Close()

	if err := s.d.close(); err != nil {
		t.Error(err)
	}
}

// post posts a form, and returns the answer's status and text.
func (s site) post(t *testing.T, path string, form url.Values) (int, string) {
	t.Helper()

	return s.do(t, http.MethodPost, path, form, nil)
}

func (s site) do(t *testing.T, method, path string, form url.Values, header http.Header) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, s.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}

	req.Header = header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	return res.StatusCode, string(body)
}

// watch opens the page of the shop's deploy, and returns what reads its updates until
// the deploy is at a situation.
func (s site) watch(t *testing.T) func(pipeline.Situation) stateView {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/deploys/shop-1.4.0/events", nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = res.Body.Close() })

	lines := bufio.NewScanner(res.Body)

	return func(want pipeline.Situation) stateView {
		t.Helper()

		for lines.Scan() {
			data, ok := strings.CutPrefix(lines.Text(), "data: ")
			if !ok {
				continue
			}

			var u update
			if err := json.Unmarshal([]byte(data), &u); err != nil {
				t.Fatal(err)
			}

			if u.State.Situation == want {
				return u.State
			}
		}

		t.Fatalf("the stream ended before the deploy was %s: %v", want, lines.Err())

		return stateView{}
	}
}

func wantStatus(t *testing.T, st stateView, path string, want pipeline.Status) {
	t.Helper()

	for _, step := range st.Steps {
		if step.Path == path {
			if step.Status != want {
				t.Errorf("%s is %s, want %s", path, step.Status, want)
			}

			return
		}
	}

	t.Errorf("%s is not among the steps %v", path, st.Steps)
}

var (
	shop   = url.Values{"service": {"shop"}, "version": {"1.4.0"}}
	goLive = url.Values{"gate": {"deploy/go-live"}}
)

func TestADeployFromStartToFinish(t *testing.T) {
	t.Parallel()

	s := open(t, t.TempDir())

	// The form's answer is the deploy's page.
	if code, body := s.post(t, "/deploys", shop); code != http.StatusOK || !strings.Contains(body, "<h1>shop-1.4.0</h1>") {
		t.Fatalf("starting it answered %d: %s", code, body)
	}

	first := s.watch(t)
	wantStatus(t, first(pipeline.SituationWaiting), "deploy/build", pipeline.StatusPassed)

	if code, body := s.post(t, "/deploys", shop); code != http.StatusConflict {
		t.Errorf("starting it again while it runs answered %d: %s", code, body)
	}

	// A page opened now has where it stands from the first update.
	second := s.watch(t)
	second(pipeline.SituationWaiting)

	if code, body := s.post(t, "/deploys/shop-1.4.0/approve", goLive); code != http.StatusNoContent {
		t.Fatalf("approving it answered %d: %s", code, body)
	}

	for _, until := range []func(pipeline.Situation) stateView{first, second} {
		st := until(pipeline.SituationFinished)
		wantStatus(t, st, "deploy/switch/us", pipeline.StatusPassed)

		if st.Live {
			t.Error("a finished deploy is shown as live")
		}
	}

	if code, body := s.post(t, "/deploys", shop); code != http.StatusConflict {
		t.Errorf("starting a finished deploy answered %d: %s", code, body)
	}
}

func TestADeployStoppedAndResumed(t *testing.T) {
	t.Parallel()

	s := open(t, t.TempDir())
	s.post(t, "/deploys", shop)

	until := s.watch(t)
	until(pipeline.SituationWaiting)

	if code, body := s.post(t, "/deploys/shop-1.4.0/stop", url.Values{"mode": {"graceful"}}); code != http.StatusNoContent {
		t.Fatalf("stopping it answered %d: %s", code, body)
	}

	wantStatus(t, until(pipeline.SituationResume), "deploy/switch/eu", pipeline.StatusNotReached)

	// The same page shows the next attempt.
	if code, body := s.post(t, "/deploys/shop-1.4.0/resume", nil); code != http.StatusNoContent {
		t.Fatalf("resuming it answered %d: %s", code, body)
	}

	until(pipeline.SituationWaiting)
	s.post(t, "/deploys/shop-1.4.0/approve", goLive)
	until(pipeline.SituationFinished)
}

// A server that is stopped stops its deploys, and the next one resumes them.
func TestADeployOutlivesTheServer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	before, err := openDeploys(dir, pipeline.WithClock(noWait{}))
	if err != nil {
		t.Fatal(err)
	}

	if err := before.start(t.Context(), release{Service: "shop", Version: "1.4.0"}); err != nil {
		t.Fatal(err)
	}

	if err := before.close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, dir)

	if _, body := s.do(t, http.MethodGet, "/", nil, nil); !strings.Contains(body, `<a href="/deploys/shop-1.4.0">`) {
		t.Errorf("the deploy is not listed: %s", body)
	}

	until := s.watch(t)
	until(pipeline.SituationResume)
	s.post(t, "/deploys/shop-1.4.0/resume", nil)
	until(pipeline.SituationWaiting)
	s.post(t, "/deploys/shop-1.4.0/approve", goLive)
	until(pipeline.SituationFinished)
}

func TestRefusals(t *testing.T) {
	t.Parallel()

	s := open(t, t.TempDir())
	s.post(t, "/deploys", shop)
	s.watch(t)(pipeline.SituationWaiting)

	for name, tc := range map[string]struct {
		method, path string
		form         url.Values
		header       http.Header
		want         int
	}{
		"no such page":     {http.MethodGet, "/deploys/other", nil, nil, http.StatusNotFound},
		"a path as a name": {http.MethodPost, "/deploys", url.Values{"service": {"../../x"}, "version": {"1"}}, nil, http.StatusNotFound},
		"no such gate":     {http.MethodPost, "/deploys/shop-1.4.0/approve", nil, nil, http.StatusConflict},
		"another site": {
			http.MethodPost, "/deploys/shop-1.4.0/approve", goLive,
			http.Header{"Origin": {"https://elsewhere.example"}},
			http.StatusForbidden,
		},
	} {
		if code, body := s.do(t, tc.method, tc.path, tc.form, tc.header); code != tc.want {
			t.Errorf("%s: answered %d, want %d: %s", name, code, tc.want, body)
		}
	}
}
