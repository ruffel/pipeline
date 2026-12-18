// Package readme holds the Go code of the repository's README.md, so that it
// is compiled and linted like the other examples. The root module's
// readme_doc_test.go fails when a ```go block of the README is not found, as
// written, in a .go file here, tests included, or in another example: change
// the two together.
//
// Each package is a stage or a section of the README:
//
//   - first: "A first pipeline", whole.
//   - resumable: "Make it resumable", with a file journal and a failing step.
//   - checked: "Steps that check their own work".
//   - undoable: "Make it undoable".
//   - tool: "A tool around it", the program the tutorial ends with. Its
//     tests are the ones "Testing" shows, so that they are run as well.
//   - funcs: "Steps from functions": a step from StepFuncs, wrapped with
//     Wrap and WrapWith.
//   - command: "Running a command". examples/02-demo runs the same step.
//   - invokerecipe: "Running a command with invoke": the step, run against
//     invoke's fake in its tests, and a plan with a group for each host.
//   - upgrade: "Bigger plans": its plan, recorded values and gate. Its test
//     holds the Describe tree in testdata to what the plan prints.
//   - prechecks: "Prechecks on a resume": a group of checks that a
//     condition skips once the upgrade has begun. Its test runs the resume.
//   - typed: "Passing values between steps": a typed Record that one step
//     stores, another loads and a status command reads.
//   - inputs: "Inputs": a struct of inputs with a Secret, a step that reads
//     them, a resume that reads them back, and their consumers.
//   - operate: "Operating a run": a group a stop can't split.
//
// Two more are recipes of docs/reference.md, which nothing holds to this
// code: change the two together.
//
//   - classify: "Classifying errors": a wrapper that gives every step's
//     error a code and details from the tool's classifiers.
//   - standing: "A step left standing": a wrapper that keeps an Ensure step
//     from running once a later step has started.
package readme
