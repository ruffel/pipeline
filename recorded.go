package pipeline

import (
	"encoding/json"
	"sync"
)

// recorded is what an attempt knows of the values steps have recorded: the
// journal as the attempt found it, and the values recorded since.
type recorded struct {
	// prev is the journal as it stood when the attempt started.
	prev *State

	mu sync.Mutex
	// values are those recorded in this attempt, by path and key.
	values map[string]map[string]json.RawMessage
}

// remember keeps a value recorded in this attempt.
func (r *recorded) remember(path, key string, raw json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.values == nil {
		r.values = map[string]map[string]json.RawMessage{}
	}

	if r.values[path] == nil {
		r.values[path] = map[string]json.RawMessage{}
	}

	r.values[path][key] = raw
}

// recalled returns the latest value recorded under path and key: from this
// attempt if there is one, otherwise from the journal as it was at the start.
func (r *recorded) recalled(path, key string) (json.RawMessage, bool) {
	r.mu.Lock()
	raw, ok := r.values[path][key]
	r.mu.Unlock()

	if ok {
		return raw, true
	}

	return r.prev.Value(path, key)
}
