package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// inputsChangedError is a refusal of inputs that differ from the latest
// attempt's. It names the fields, not their values, which are the tool's to
// show or not.
func inputsChangedError(changed []string) error {
	if len(changed) == 0 || changed[0] == "" {
		return ErrInputsChanged
	}

	return fmt.Errorf("%w: %s", ErrInputsChanged, strings.Join(changed, ", "))
}

// changedInputs returns the JSON pointers of the fields that differ between
// two encoded inputs, sorted. They are compared as their digests are:
// without anything that holds nothing.
func changedInputs(before, after json.RawMessage) ([]string, error) {
	was, err := decodeInputs(before)
	if err != nil {
		return nil, err
	}

	now, err := decodeInputs(after)
	if err != nil {
		return nil, err
	}

	var changed []string

	diffInputs("", was, now, &changed)
	slices.Sort(changed)

	return changed, nil
}

func decodeInputs(encoded json.RawMessage) (any, error) {
	if len(encoded) == 0 {
		return nil, nil //nolint:nilnil // No inputs hold nothing.
	}

	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()

	var v any

	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("pipeline: inputs: %w", err)
	}

	return dropEmpty(v), nil
}

// diffInputs appends the pointer of every value that differs between was
// and now, both found at pointer at.
func diffInputs(at string, was, now any, changed *[]string) {
	switch w := was.(type) {
	case map[string]any:
		n, ok := now.(map[string]any)
		if !ok {
			break
		}

		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}

		for k := range n {
			keys[k] = true
		}

		for k := range keys {
			diffInputs(at+"/"+escapePointer(k), w[k], n[k], changed)
		}

		return
	case []any:
		n, ok := now.([]any)
		if !ok {
			break
		}

		for i := range max(len(w), len(n)) {
			index := at + "/" + strconv.Itoa(i)

			// An element that one array has and the other lacks differs,
			// even if it is null: in an array, a null holds a place.
			if i >= len(w) || i >= len(n) {
				*changed = append(*changed, index)

				continue
			}

			diffInputs(index, w[i], n[i], changed)
		}

		return
	}

	// A scalar, or a value whose kind changed. Numbers are json.Number, so
	// they compare as written.
	if was != now {
		*changed = append(*changed, at)
	}
}

// escapePointer escapes an object key for a JSON pointer (RFC 6901).
func escapePointer(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}
