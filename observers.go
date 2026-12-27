package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// JSONObserver writes every event as one line of JSON in the journal's
// format, so the file it writes can be read like a journal.
//
// The first write error stops it; [JSONObserver.Err] reports it. Observers
// don't fail runs: the journal is the record.
type JSONObserver struct {
	mu  sync.Mutex
	enc *json.Encoder
	err error
}

// NewJSONObserver returns a JSONObserver writing to w.
func NewJSONObserver(w io.Writer) *JSONObserver {
	return &JSONObserver{enc: json.NewEncoder(w)}
}

// OnEvent implements [Observer].
func (o *JSONObserver) OnEvent(_ context.Context, e Event) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.err != nil {
		return
	}

	if err := o.enc.Encode(e); err != nil {
		o.err = fmt.Errorf("pipeline: json observer: %w", err)
	}
}

// Err returns the first write error, or nil.
func (o *JSONObserver) Err() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.err
}
