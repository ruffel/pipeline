// Package operate holds the README's snippets from "Operating a run" that no
// other package does. The --stop-after run of "Stopping" is the staged
// package's.
package operate

import (
	"github.com/ruffel/pipeline"
)

// Unit is from "Stopping": a sequence that a stop must not split.
func Unit(stop, install, start, verify pipeline.Element) pipeline.GroupNode {
	return pipeline.Group("node1", stop, install, start, verify).DrainOnStop()
}
