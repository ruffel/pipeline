package pipeline

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

// keepsJSON looks at object keys and numbers, wherever they are, and never
// at a string value, however deep, or after however deep a value.
func TestFix11_KeepsJSONLooksOnlyAtKeysAndNumbers(t *testing.T) {
	t.Parallel()

	r := &redactor{secrets: []string{"s3cret!", "3456"}}

	for raw, want := range map[string]bool{
		`"s3cret!"`:                                                false,
		`["s3cret!", {"x": "s3cret!"}]`:                            false,
		`{"a": ["x", {"k": "v"}], "b": "s3cret!"}`:                 false,
		`{"a": {"b": {"c": "s3cret!"}}, "d": "s3cret!"}`:           false,
		`{"a": [], "b": {}, "c": null, "d": true, "e": "s3cret!"}`: false,
		`{"s3cret!": 1}`:                                           true,
		`[{"s3cret!": 1}]`:                                         true,
		`{"a": ["s3cret!"], "b": {"c": "s3cret!"}, "s3cret!": 1}`:  true,
		`{"a": [1, 2], "x-s3cret!-y": null}`:                       true,
		`{"n": 123456}`:                                            true,
		`[1, 23456.5]`:                                             true,
		`{"\u0073\u0033cret!": 1}`:                                 true,
		`{"a": 1, "a": 2, "s3cret!": 3, "s3cret!": 4}`:             true,
	} {
		assert.Equal(t, want, r.keepsJSON(json.RawMessage(raw)), raw)
	}

	assert.False(t, (&redactor{}).keepsJSON(json.RawMessage(`{"s3cret!": 1}`)), "no secrets, nothing to find")
}
