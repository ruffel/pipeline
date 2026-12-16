// Package operate holds the README's snippets from "Operating a run".
package operate

import "github.com/ruffel/pipeline"

// Unit is from "Stopping": a sequence that a stop must not split.
func Unit(stop, install, start, verify pipeline.Element) pipeline.GroupNode {
	return pipeline.Group("node1", stop, install, start, verify).DrainOnStop()
}

// Consumers is from "Inputs": which steps use which fields of the inputs.
func Consumers() pipeline.Option {
	return pipeline.WithInputConsumers(map[string][]string{
		"/hosts/0": {"install/node1"},
		"/hosts/1": {"install/node2"},
		"/license": {"install/activate"},
	})
}
