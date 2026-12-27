package pipeline

// SPIKE: a group whose children are decided during the run. Not for merging
// as it stands; see the design doc's "Runtime-discovered work" section.

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
)

// ExpandNode is a group whose children are built during the run, once, from
// a value an earlier step recorded. Build one with [Expand].
type ExpandNode struct {
	name        string
	description string
	labels      L
	from        OrderSource
	build       func(json.RawMessage) (GroupNode, error)
}

func (ExpandNode) element() {}

// Expand returns a group whose children are decided during the run. When the
// run reaches it, build is called with the value recorded for from, and the
// group it returns runs in this element's place, under this element's name.
// The journal records the value and the group's shape, so a resume and a
// rollback rebuild the same group from the same value, and refuse with
// [ErrPlanChanged] if build no longer returns that shape.
//
// build must be a function of its argument alone.
func Expand[T any](name string, from Record[T], build func(T) (GroupNode, error)) ExpandNode {
	return ExpandNode{
		name: name,
		from: OrderSource{Path: from.Step, Key: from.Key},
		build: func(raw json.RawMessage) (GroupNode, error) {
			var v T
			if err := json.Unmarshal(raw, &v); err != nil {
				return GroupNode{}, fmt.Errorf("decode %s %q: %w", from.Step, from.Key, err)
			}

			return build(v)
		},
	}
}

// expandSettings are an Expand element's, on its node.
type expandSettings struct {
	from  OrderSource
	build func(json.RawMessage) (GroupNode, error)
}

// expansion is an Expand element's group as an attempt built it: the value it
// was built from and the shape it had.
type expansion struct {
	value json.RawMessage
	spec  NodeSpec
}

func (b *builder) expand(parent *node, e ExpandNode) *node {
	n := b.base(parent, e.name, e.description, KindGroup, e.labels)
	n.expand = &expandSettings{from: e.from, build: e.build}

	switch {
	case e.build == nil:
		b.failf(n.path, "Expand needs a build function")
	case e.from.Path == "" || e.from.Key == "":
		b.failf(n.path, "Expand needs a Record with a Step and a Key")
	}

	return n
}

// built builds the group an Expand element runs, from raw. It is the
// element's own node, with the children, settings and handler build gave it.
func (n *node) built(raw json.RawMessage) (out *node, err error) {
	var g GroupNode

	err = safely(func() error {
		var berr error

		g, berr = n.expand.build(raw)

		return berr
	})
	if err != nil {
		return nil, fmt.Errorf("pipeline: %s: build: %w", n.path, err)
	}

	// The group runs under the element's name, whatever build called it.
	g.name = n.name

	b := &builder{}
	stub := &node{path: path.Dir(n.path), labels: n.labels}
	out = b.group(stub, g)

	if err := errors.Join(b.errs...); err != nil {
		return nil, fmt.Errorf("pipeline: %s: the group build returned is not valid: %w", n.path, err)
	}

	return out, nil
}

// sameShape reports whether two specs have the same elements, by path and
// kind, in the same order: what Plan.Fingerprint compares.
func sameShape(a, b NodeSpec) bool {
	fa, fb := flatten(a), flatten(b)

	return slices.EqualFunc(fa, fb, func(x, y NodeSpec) bool {
		return x.Path == y.Path && x.Kind == y.Kind && (x.Expand == nil) == (y.Expand == nil)
	})
}

// rebuild builds an Expand element's group again from what an attempt
// recorded, and refuses if build no longer gives it the same shape.
func (n *node) rebuild(rec expansion) (*node, error) {
	out, err := n.built(rec.value)
	if err != nil {
		return nil, err
	}

	if !sameShape(out.spec(), rec.spec) {
		return nil, fmt.Errorf("%w: %s builds a different group from the value an earlier attempt expanded it with",
			ErrPlanChanged, n.path)
	}

	return out, nil
}

// expanded returns the group an Expand element runs in this attempt, the
// value it came from, and whether that was settled by an earlier attempt.
func (r *runner) expanded(n *node) (*node, json.RawMessage, error) {
	if rec, ok := r.prior.expansions[n.path]; ok {
		out, err := n.rebuild(rec)
		if err != nil {
			return nil, nil, err
		}

		r.noteExpanded(out)

		return out, rec.value, nil
	}

	raw, ok := r.recorded.recalled(n.expand.from.Path, n.expand.from.Key)
	if !ok {
		return nil, nil, fmt.Errorf("pipeline: %s has recorded no %q to expand %s from",
			n.expand.from.Path, n.expand.from.Key, n.path)
	}

	out, err := n.built(raw)
	if err != nil {
		return nil, nil, err
	}

	r.noteExpanded(out)

	return out, raw, nil
}

// noteExpanded makes the steps of an expanded group known to the attempt,
// so their recorded values can be read by path.
func (r *runner) noteExpanded(g *node) {
	r.expMu.Lock()
	defer r.expMu.Unlock()

	if r.expSteps == nil {
		r.expSteps = map[string]bool{}
	}

	g.walk(func(n *node) {
		if n.kind != KindGroup && n.kind != KindGate {
			r.expSteps[n.path] = true
		}
	})
}

// isStep reports whether path is a step of the plan, or of a group the
// attempt has expanded.
func (r *runner) isStep(path string) bool {
	if r.plan.steps[path] {
		return true
	}

	r.expMu.Lock()
	defer r.expMu.Unlock()

	return r.expSteps[path]
}

// rebuiltAll builds again every Expand element's group that the journal's
// attempts expanded, for a rollback to walk: by path, each with every group
// built for it, oldest first. Nested Expand elements are rebuilt inside the
// groups that hold them.
func rebuiltAll(prior *State, root *node) (map[string][]*node, error) {
	out := map[string][]*node{}

	var errs []error

	var visit func(n *node)

	visit = func(n *node) {
		if n.expand != nil {
			for _, rec := range prior.expandedIn[n.path] {
				g, err := n.rebuild(rec)
				if err != nil {
					errs = append(errs, err)

					continue
				}

				out[n.path] = append(out[n.path], g)

				for _, c := range g.children {
					c.walk(visit)
				}
			}
		}
	}

	root.walk(visit)

	return out, errors.Join(errs...)
}
