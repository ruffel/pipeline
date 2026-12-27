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
//   - tool: "A tool around it", the program the tutorial ends with, in the
//     shape of examples/01-quickstart. Its tests are the ones "Testing"
//     shows, so that they are run as well.
//   - funcs: "Steps from functions": a step from StepFuncs, wrapped with
//     Wrap, and with WrapWith in docs/recipes.md.
//   - steptools: "What a step has to hand": a step that names its targets
//     and reports while a long call runs, and a wait on the run's clock,
//     which the reference's "What a step can do" shows.
//   - upgrade: "Bigger plans": its plan, recorded values and gate. Its test
//     holds the Describe tree in testdata to what the plan prints.
//   - prechecks: "Prechecks on a resume": a group of checks that a
//     condition skips once the upgrade has begun. Its test runs the resume.
//   - staged: "Gates" and "Stopping": the tool with a gate, an approve
//     command and a run command that takes --stop-after.
//   - inputs: "Inputs": a struct of inputs with a Secret, a step that reads
//     them, a resume that reads them back, and their consumers.
//   - operate: "Operating a run": a group a stop can't split.
//
// More are the code of docs/recipes.md and docs/reference.md, which no test
// holds to this code: change the two together.
//
//   - command: "Running a command". examples/02-demo runs the same step.
//   - invokerecipe: "Running a command with invoke": the step, run against
//     invoke's fake in its tests, and a plan with a group for each host.
//   - typed: the reference's "Typed recorded values and inputs": a typed
//     Record that one step stores, another loads and a status command reads.
//   - classify: "Classifying errors": a wrapper that gives every step's
//     error a code and details from the tool's classifiers.
//   - standing: "A step left standing": a wrapper that keeps an Ensure step
//     from running once a later step has started.
//   - childplan: "A plan inside a step": a step that runs a plan of its own,
//     on a journal of its own. Its tests crash the parent at every point.
package readme
