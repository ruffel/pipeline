package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/slogtest"
	"time"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logged runs a plan of one step that calls do, with opts, and returns the
// run's events and the messages it wrote as "level: message".
func logged(t *testing.T, do func(*pipeline.StepContext), opts ...pipeline.Option) (outcome, []string) {
	t.Helper()

	out := runPlan(t, t.Context(), mustPlan(t, pipeline.Effect("s", pipeline.StepFunc(
		func(_ context.Context, sc *pipeline.StepContext) error {
			do(sc)

			return nil
		}))), opts...)
	require.NoError(t, out.err)

	return out, messages(out.events)
}

// messages returns the message events among events, as "level: message".
func messages(events []pipeline.Event) []string {
	var got []string

	for _, e := range events {
		if e.Kind == pipeline.EventMessage {
			got = append(got, string(e.Level)+": "+e.Message)
		}
	}

	return got
}

func TestLogger_MapsSlogLevelsToMessageLevels(t *testing.T) {
	t.Parallel()

	var enabled []bool

	out, got := logged(t, func(sc *pipeline.StepContext) {
		log := sc.Logger()
		ctx := context.Background()

		for _, l := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
			enabled = append(enabled, log.Enabled(ctx, l))
		}

		log.Debug("debug is dropped")
		log.Info("info")
		log.Log(ctx, slog.LevelInfo+2, "between info and warn")
		log.Warn("warn")
		log.Error("error")
		log.Log(ctx, slog.LevelError+4, "above error")
	})

	assert.Equal(t, []bool{false, true, true, true}, enabled)
	assert.Equal(t, []string{
		"info: info",
		"info: between info and warn",
		"warn: warn",
		"warn: error",
		"warn: above error",
	}, got)

	assert.Empty(t, out.state.Warnings(), "an Error record is a message, not a recorded warning")
	assert.Equal(t, []string{
		"run.started p",
		"step.started p/s",
		"step.running p/s",
		"message p/s",
		"message p/s",
		"message p/s",
		"message p/s",
		"message p/s",
		"step.finished p/s passed",
		"run.finished p passed",
	}, pipelinetest.Trace(out.events, pipeline.EventMessage))
}

func TestLogger_WritesAttributesAfterTheMessage(t *testing.T) {
	t.Parallel()

	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	_, got := logged(t, func(sc *pipeline.StepContext) {
		sc.Logger().Info("fetched",
			"url", "https://example.com/a?b=c",
			"bytes", 1024,
			"ok", true,
			"took", 1500*time.Millisecond,
			"at", when,
			"ratio", 0.5,
			"err", errors.New("disk full"),
			"note", "two words",
			"quote", `say "hi"`,
			"empty", "",
			"lines", "one\ntwo",
			"stringer", net("10.0.0.0/8"),
			"secret", pipeline.NewSecret("never shown"),
		)
	})

	require.Len(t, got, 1)
	assert.Equal(t, `info: fetched url="https://example.com/a?b=c" bytes=1024 ok=true took=1.5s `+
		`at=2026-01-02T03:04:05Z ratio=0.5 err="disk full" note="two words" quote="say \"hi\"" `+
		`empty="" lines="one\ntwo" stringer=10.0.0.0/8 secret=[secret]`, got[0])
}

// net is a Stringer.
type net string

func (n net) String() string { return string(n) }

func TestLogger_KeepsAMessageOfSeveralLinesAsInfoDoes(t *testing.T) {
	t.Parallel()

	_, got := logged(t, func(sc *pipeline.StepContext) {
		sc.Info("first\nsecond")
		sc.Logger().Info("first\nsecond", "k", "v")
	})

	assert.Equal(t, []string{"info: first\nsecond", "info: first\nsecond k=v"}, got)
}

func TestLogger_PrefixesKeysWithGroups(t *testing.T) {
	t.Parallel()

	_, got := logged(t, func(sc *pipeline.StepContext) {
		log := sc.Logger().With("host", "db1")

		log.Info("plain")
		log.Info("group", slog.Group("req", "id", 7, slog.Group("user", "name", "ann")))
		log.Info("inline", slog.Group("", "a", 1), "b", 2)
		log.LogAttrs(context.Background(), slog.LevelInfo, "empty", slog.Group("nothing"), slog.Attr{}, slog.Int("c", 3))

		sub := log.WithGroup("http").With("method", "GET").WithGroup("resp")
		sub.Info("nested", "status", 200)
		sub.Info("no attrs of its own")
		log.WithGroup("").Info("unnamed group", "d", 4)
	})

	assert.Equal(t, []string{
		"info: plain host=db1",
		"info: group host=db1 req.id=7 req.user.name=ann",
		"info: inline host=db1 a=1 b=2",
		"info: empty host=db1 c=3",
		"info: nested host=db1 http.method=GET http.resp.status=200",
		"info: no attrs of its own host=db1 http.method=GET",
		"info: unnamed group host=db1 d=4",
	}, got)
}

// lazy is a LogValuer.
type lazy struct{ v string }

func (l lazy) LogValue() slog.Value { return slog.StringValue(l.v) }

func TestLogger_ResolvesLogValuers(t *testing.T) {
	t.Parallel()

	_, got := logged(t, func(sc *pipeline.StepContext) {
		sc.Logger().With("w", lazy{"from with"}).Info("m", "r", lazy{"from record"})
	})

	assert.Equal(t, []string{`info: m w="from with" r="from record"`}, got)
}

// loggerSecrets holds secrets for the logger to be given.
type loggerSecrets struct {
	Password pipeline.Secret
	Awkward  pipeline.Secret
	Key      pipeline.Secret
}

func TestLogger_RedactsInputSecretsInMessagesKeysAndValues(t *testing.T) {
	t.Parallel()

	in := loggerSecrets{
		Password: pipeline.NewSecret(adminPassword),
		// A value with characters that quoting escapes: masked before it is
		// quoted, or the escaped form would slip past the redactor.
		Awkward: pipeline.NewSecret(awkwardSecret),
		Key:     pipeline.NewSecret("line one\nline two"),
	}

	out, got := logged(t, func(sc *pipeline.StepContext) {
		s, ok := pipeline.InputsOf[loggerSecrets](sc)
		if !ok {
			return
		}

		log := sc.Logger().With("password", s.Password.Reveal())

		log.Info("connecting with "+s.Password.Reveal(),
			"awkward", s.Awkward.Reveal(),
			"key", s.Key.Reveal(),
			s.Password.Reveal(), "as a key",
			"secret", s.Password,
			slog.Group("g", "nested", "x "+s.Awkward.Reveal()+" y"))
		log.WithGroup(s.Password.Reveal()).Warn("in a group", "k", "v")
	}, pipeline.WithInputs(in))

	assert.Equal(t, []string{
		`info: connecting with [secret] password=[secret] awkward=[secret] key=[secret] ` +
			`[secret]="as a key" secret=[secret] g.nested="x [secret] y"`,
		`warn: in a group password=[secret] [secret].k=v`,
	}, got)

	for _, e := range out.events {
		for _, s := range []string{adminPassword, awkwardSecret, strconv.Quote(awkwardSecret), "line two"} {
			assert.NotContains(t, e.Message, s)
		}
	}
}

func TestLogger_AppliesTheRunsRedactor(t *testing.T) {
	t.Parallel()

	_, got := logged(t, func(sc *pipeline.StepContext) {
		sc.Logger().Warn("login", "token", "has hunter2 in it", "plain", "hunter2")
	}, pipeline.WithRedactor(hideSecret))

	assert.Equal(t, []string{`warn: login token="has *** in it" plain=***`}, got)
}

func TestLogger_DropsRecordsOnceTheStepHasReturned(t *testing.T) {
	t.Parallel()

	var kept *slog.Logger

	out, got := logged(t, func(sc *pipeline.StepContext) {
		kept = sc.Logger().With("a", 1)
		kept.Info("while running")
	})

	assert.False(t, kept.Enabled(context.Background(), slog.LevelError))
	assert.NotPanics(t, func() { kept.Error("after return", "b", 2) })
	assert.Equal(t, []string{"info: while running a=1"}, got)
	assert.Len(t, messages(out.events), 1)

	var zero pipeline.StepContext

	log := zero.Logger()
	assert.False(t, log.Enabled(context.Background(), slog.LevelInfo))
	assert.NotPanics(t, func() { log.Info("nothing", "k", "v") })
}

func TestLogger_IsSafeFromSeveralGoroutines(t *testing.T) {
	t.Parallel()

	const workers, each = 8, 50

	_, got := logged(t, func(sc *pipeline.StepContext) {
		base := sc.Logger().With("step", "s")

		var wg sync.WaitGroup

		for w := range workers {
			wg.Go(func() {
				log := base.WithGroup("w").With("n", w)

				for i := range each {
					log.Info("tick", "i", i)
				}
			})
		}

		wg.Wait()
	})

	require.Len(t, got, workers*each)

	seen := map[string]bool{}
	for _, m := range got {
		seen[m] = true
	}

	assert.Len(t, seen, workers*each, "every record is written once, whole")
	assert.True(t, seen["info: tick step=s w.n=3 w.i=49"])
}

// TestLogger_PassesSlogtest runs the standard library's checks on the
// handler. Each check gets a step of its own, which waits while the check
// logs, and the one message it writes is read back.
func TestLogger_PassesSlogtest(t *testing.T) {
	t.Parallel()

	var (
		release chan struct{}
		events  chan []pipeline.Event
	)

	newHandler := func(t *testing.T) slog.Handler {
		t.Helper()

		got := make(chan *pipeline.StepContext)
		release = make(chan struct{})
		events = make(chan []pipeline.Event, 1)

		plan := mustPlan(t, pipeline.Effect("s", pipeline.StepFunc(
			func(_ context.Context, sc *pipeline.StepContext) error {
				got <- sc

				<-release

				return nil
			})))

		go func() {
			j := pipeline.MemoryJournal()
			_, _ = pipeline.Run(context.Background(), plan, j)

			all, _ := j.Events()
			events <- all
		}()

		return (<-got).Logger().Handler()
	}

	result := func(t *testing.T) map[string]any {
		t.Helper()

		close(release)

		var msgs []pipeline.Event

		for _, e := range <-events {
			if e.Kind == pipeline.EventMessage {
				msgs = append(msgs, e)
			}
		}

		if strings.HasSuffix(t.Name(), "/zero-time") {
			t.Skip("the run's clock stamps every message, whatever the record's time")
		}

		require.Len(t, msgs, 1)

		return parseLogged(t, msgs[0])
	}

	slogtest.Run(t, newHandler, result)
}

// parseLogged reads a message the logger wrote back into the form slogtest
// checks: the message, then key=value pairs, with dotted keys as groups. It
// expects a message of one word.
func parseLogged(t *testing.T, e pipeline.Event) map[string]any {
	t.Helper()

	m := map[string]any{
		slog.TimeKey:  e.TS,
		slog.LevelKey: strings.ToUpper(string(e.Level)),
	}

	msg, rest, _ := strings.Cut(e.Message, " ")
	m[slog.MessageKey] = msg

	for rest != "" {
		key, after, ok := strings.Cut(rest, "=")
		require.True(t, ok, "no = in %q", rest)

		var value string

		if strings.HasPrefix(after, `"`) {
			quoted, err := strconv.QuotedPrefix(after)
			require.NoError(t, err)

			value, err = strconv.Unquote(quoted)
			require.NoError(t, err)

			after = after[len(quoted):]
		} else {
			value, after, _ = strings.Cut(after, " ")
			after = " " + after
		}

		rest = strings.TrimPrefix(after, " ")

		into := m
		names := strings.Split(key, ".")

		for _, g := range names[:len(names)-1] {
			sub, ok := into[g].(map[string]any)
			if !ok {
				sub = map[string]any{}
				into[g] = sub
			}

			into = sub
		}

		into[names[len(names)-1]] = value
	}

	return m
}

// A step can give a library a standard logger. Its records are the step's
// messages, with their attributes after the text.
func ExampleStepContext_Logger() {
	fetch := func(ctx context.Context, sc *pipeline.StepContext) error {
		download(ctx, sc.Logger(), "https://example.com/app.tar.gz")

		return nil
	}

	plan, err := pipeline.NewPlan("deploy", pipeline.Effect("fetch", pipeline.StepFunc(fetch)))
	if err != nil {
		fmt.Println(err)

		return
	}

	_, err = pipeline.Run(context.Background(), plan, pipeline.MemoryJournal(), shown()...)
	fmt.Println("error:", err)

	// Output:
	// ▶ deploy
	//     │ fetch: [INFO] downloading url=https://example.com/app.tar.gz
	//     │ fetch: [WARN] slow mirror url=https://example.com/app.tar.gz mirror.region=eu took=12s
	//   ✓ fetch
	// ✓ deploy passed
	// error: <nil>
}

// download stands for a library that logs to a *slog.Logger it is given.
func download(ctx context.Context, log *slog.Logger, url string) {
	log = log.With("url", url)
	log.DebugContext(ctx, "resolving mirror")
	log.InfoContext(ctx, "downloading")
	log.WarnContext(ctx, "slow mirror", slog.Group("mirror", "region", "eu"), "took", 12*time.Second)
}

// panicky is a value whose String method panics.
type panicky struct{}

func (panicky) MarshalText() ([]byte, error) { panic("cannot marshal") }

// A value whose own methods panic, such as a typed nil error, never fails
// the step: a nil pointer is written <nil>, as slog.TextHandler writes it,
// and any other panic is written in its place.
func TestLogger_SurvivesValuesThatPanic(t *testing.T) {
	t.Parallel()

	var nilErr *fs.PathError

	_, got := logged(t, func(sc *pipeline.StepContext) {
		sc.Logger().Info("result", "err", nilErr, "v", panicky{})
	})

	assert.Equal(t, []string{`info: result err=<nil> v="!PANIC: cannot marshal"`}, got)
}
