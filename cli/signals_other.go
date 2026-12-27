//go:build !unix

package cli

import "os"

// osSignalName names the signals only some systems have.
func osSignalName(os.Signal) string { return "" }
