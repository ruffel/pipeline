package pipeline

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"
)

// DefaultChatterLimit is how many output, message, custom and retry events an
// [AsyncObserver] holds for a slow observer before it drops the oldest.
const DefaultChatterLimit = 1024

// AsyncObserver hands events to another observer on its own goroutine, so a
// slow observer (a terminal, a socket, a pipe) never stalls the run. Put
// every observer that writes somewhere that can block behind one.
//
// While the wrapped observer is behind, events wait in a queue with a policy
// for each kind:
//
//   - Lifecycle events (run, group and step events, values and items) are
//     never dropped. Their queue is unbounded; the plan's size bounds it in
//     practice.
//   - Progress keeps only the latest event for each step and key.
//   - Output, messages, custom events and retries keep the newest
//     chatterLimit; older ones are dropped. Before the next event it
//     delivers, the observer then receives a warning message saying how many
//     were dropped. That warning is not in the journal: its Seq is 0.
//
// Order is kept, except that a newer progress event replaces an older one
// for the same step and key.
//
// A panic in the wrapped observer stops delivery; [AsyncObserver.Err] reports
// it.
//
// [Run], [Rollback] and [Follow] call [AsyncObserver.Flush] before they
// return, so the run's last events have been delivered by then, and one
// AsyncObserver can serve several runs in turn. Flush also flushes the
// wrapped observer when that is a [Flusher], so an AsyncObserver in front of
// another is waited for all the way through. Delivery runs on a goroutine
// only while events are waiting, so an AsyncObserver that is never closed
// holds nothing once it is idle. [AsyncObserver.Close] is for when it should
// take no more events.
type AsyncObserver struct {
	next  Observer
	limit int

	mu       sync.Mutex
	pending  *list.List               // of queued, in delivery order
	chatter  []*list.Element          // chatter in pending, oldest first
	progress map[string]*list.Element // latest progress in pending, by step and key
	dropped  int                      // chatter dropped since the last notice
	closed   bool
	err      error
	// idle is closed when the delivery goroutine has nothing left to do and
	// ends. It is nil while no goroutine is running.
	idle chan struct{}
}

type queued struct {
	ctx   context.Context //nolint:containedctx // Handed to the wrapped observer with its event.
	event Event
}

// NewAsyncObserver returns an observer that delivers events to next on a
// goroutine of its own. chatterLimit caps waiting output, message, custom and
// retry events; zero or less means [DefaultChatterLimit].
func NewAsyncObserver(next Observer, chatterLimit int) *AsyncObserver {
	if chatterLimit <= 0 {
		chatterLimit = DefaultChatterLimit
	}

	return &AsyncObserver{
		next:     next,
		limit:    chatterLimit,
		pending:  list.New(),
		progress: map[string]*list.Element{},
	}
}

// OnEvent implements [Observer]. It queues e and returns at once. Events
// that arrive after Close are ignored.
func (a *AsyncObserver) OnEvent(ctx context.Context, e Event) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed || a.err != nil {
		return
	}

	item := &queued{ctx: ctx, event: e}

	switch {
	case e.Kind == EventProgress:
		key := e.Path + "\x00" + e.Key
		if old, ok := a.progress[key]; ok {
			a.pending.Remove(old)
		}

		a.progress[key] = a.pending.PushBack(item)
	case !e.Kind.Durable():
		a.chatter = append(a.chatter, a.pending.PushBack(item))

		if len(a.chatter) > a.limit {
			a.pending.Remove(a.chatter[0])
			a.popChatter()
			a.dropped++
		}
	default:
		a.pending.PushBack(item)
	}

	if a.idle == nil {
		a.idle = make(chan struct{})

		go a.loop()
	}
}

// Flush waits until every event queued has been delivered, or ctx is done.
// If the wrapped observer is itself a [Flusher], such as another
// AsyncObserver, Flush then flushes it with what is left of ctx and returns
// its error, so the events have reached the end of the chain. It returns
// ctx's error if the wrapped observer did not catch up in time; delivery then
// carries on in the background. The observer keeps taking events after a
// Flush.
func (a *AsyncObserver) Flush(ctx context.Context) error {
	a.mu.Lock()
	idle := a.idle
	a.mu.Unlock()

	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if f, ok := a.next.(Flusher); ok {
		return f.Flush(ctx)
	}

	return nil
}

// Close stops accepting events and waits until those queued have been
// delivered, or ctx is done. Like Flush, it flushes the wrapped observer if
// that is a [Flusher]; it does not close it. It returns ctx's error if the wrapped observer
// did not catch up in time; delivery then carries on in the background.
func (a *AsyncObserver) Close(ctx context.Context) error {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()

	return a.Flush(ctx)
}

// Err returns the panic that stopped delivery, if the wrapped observer
// panicked.
func (a *AsyncObserver) Err() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.err
}

// loop delivers queued events until there are none left.
func (a *AsyncObserver) loop() {
	for {
		item, notice, ok := a.take()
		if !ok {
			return
		}

		if notice > 0 {
			warning := Event{
				Kind: EventMessage, Level: LevelWarn, TS: item.event.TS, Run: item.event.Run,
				Message: fmt.Sprintf("observer fell behind: %d output and message events were dropped", notice),
			}

			// After a panic the queue is empty, and take ends the loop.
			if !a.deliver(item.ctx, warning) {
				continue
			}
		}

		a.deliver(item.ctx, item.event)
	}
}

// take returns the next event with the number of chatter events dropped
// since the last notice. When the queue is empty it reports false, and the
// loop ends: the next event starts another.
func (a *AsyncObserver) take() (*queued, int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	front := a.pending.Front()
	if front == nil {
		close(a.idle)
		a.idle = nil

		return nil, 0, false
	}

	a.pending.Remove(front)

	item, _ := front.Value.(*queued)

	switch {
	case item.event.Kind == EventProgress:
		delete(a.progress, item.event.Path+"\x00"+item.event.Key)
	case !item.event.Kind.Durable():
		a.popChatter()
	}

	notice := a.dropped
	a.dropped = 0

	return item, notice, true
}

// popChatter drops the oldest chatter entry, clearing its slot so the
// backing array doesn't keep a delivered event alive.
func (a *AsyncObserver) popChatter() {
	a.chatter[0] = nil
	a.chatter = a.chatter[1:]

	if len(a.chatter) == 0 {
		a.chatter = nil
	}
}

// deliver calls the wrapped observer, and reports false if it panicked.
func (a *AsyncObserver) deliver(ctx context.Context, e Event) bool {
	v := observe(ctx, a.next, e)
	if v == nil {
		return true
	}

	// Format the panic before taking the lock: the value's Error or String
	// method is user code and may block. (fmt itself recovers a panic in it.)
	err := fmt.Errorf("pipeline: async observer: %T panicked: %v", a.next, v)

	a.mu.Lock()
	a.err = err
	a.pending.Init()
	a.chatter, a.progress = nil, map[string]*list.Element{}
	a.mu.Unlock()

	return false
}

// flushObservers calls Flush on each observer that is a [Flusher], and waits
// for them all for up to timeout, however ctx ends. A timeout below zero
// means not to wait.
func flushObservers(ctx context.Context, observers []Observer, timeout time.Duration) {
	if timeout < 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	for _, o := range observers {
		if f, ok := o.(Flusher); ok {
			flush(ctx, f)
		}
	}
}

// flush calls f.Flush, ignoring its error and recovering a panic in it.
func flush(ctx context.Context, f Flusher) {
	defer func() { _ = recover() }()

	_ = f.Flush(ctx)
}
