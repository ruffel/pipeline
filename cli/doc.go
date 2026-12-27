// Package cli has what a command-line tool built on
// [github.com/ruffel/pipeline] needs at its terminal, and other programs do
// not: gates approved at a prompt ([StdinApprover], [LineApprover]), a run
// that signals stop ([HandleSignals]), and the text of a plan and of a
// journal's state ([Describe], [DescribeState]).
//
// The observers are packages of their own, as a server may want one too:
// see [github.com/ruffel/pipeline/observers/plain] and
// [github.com/ruffel/pipeline/observers/slogobs].
package cli
