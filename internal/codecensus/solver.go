package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

type body struct {
	id               int
	sig              *types.Signature
	free             []types.Object
	entry            *step
	literal          bool
	observeFormation bool
}

type step struct {
	pos      token.Pos // lexical checkpoint; inner operand steps need no scope changes
	next     []*step
	run      func(*workItem, *flow)
	transfer func(*workItem, *flow)
}

type applicationKey struct {
	body  *body
	input string
	seed  bool
}

type application struct {
	key         applicationKey
	points      map[*step]map[string]*workItem
	returns     map[string]*flow
	subscribers map[*workItem]bool
}

type workItem struct {
	*census
	app   *application
	pc    *step
	state *flow
}

func newCensus(source *sourceImporter) *census {
	return &census{
		sourceImporter: source, fields: map[types.Object]*node{}, globals: map[types.Object]*node{},
		params: map[types.Object]*node{}, constants: map[value]*node{},
		bodies: map[*types.Signature]*body{}, funcs: map[*types.Func]*body{}, literals: map[*ast.FuncLit]*body{},
		captured: map[types.Object]bool{}, applications: map[applicationKey]*application{}, pending: map[*workItem]bool{},
		exports: map[*node]map[string]*flow{}, readers: map[*node]map[*workItem]bool{}, inputs: map[*node]bool{},
		escapeSites: map[int]*node{}, waiting: map[*workItem]bool{},
	}
}

func (c *census) id() int { c.nextID++; return c.nextID }

func (c *census) shared(m map[types.Object]*node, obj types.Object) *node {
	if n := m[obj]; n != nil {
		return n
	}
	n := &node{id: c.id(), edges: map[*node]bool{}}
	m[obj] = n
	return n
}

func (c *census) field(obj types.Object) *node { return c.shared(c.fields, obj) }

func (c *census) constant(v value) datum {
	n := c.constants[v]
	if n == nil {
		n = &node{id: c.id(), values: []value{v}}
		c.constants[v] = n
	}
	return datum{facts: []*node{n}}
}

func (c *census) unknown(pos token.Pos) datum { return c.constant(value{pos: pos, unknown: true}) }

func (c *census) link(to, from *node) {
	if to != from && !to.edges[from] {
		to.edges[from] = true
		for reader := range c.readers[to] {
			c.schedule(reader)
		}
	}
}

func (c *census) schedule(item *workItem) {
	if !c.pending[item] {
		c.pending[item] = true
		c.queue = append(c.queue, item)
	}
}

func (c *census) reach(app *application, pc *step, state *flow) {
	runner := workItem{census: c, app: app}
	for pc != nil && !pc.pos.IsValid() && pc.run == nil && len(pc.next) <= 1 {
		if pc.transfer != nil {
			pc.transfer(&runner, state)
		}
		if len(pc.next) == 0 {
			return
		}
		pc = pc.next[0]
	}
	if pc == nil {
		return
	}
	if pc.pos.IsValid() {
		for obj := range state.locals {
			if obj.Parent() != nil && !obj.Parent().Contains(pc.pos) {
				delete(state.locals, obj)
			}
		}
		for obj := range state.bindings {
			if obj.Parent() != nil && !obj.Parent().Contains(pc.pos) {
				// A free binding's declaration scope contains the literal's source,
				// including nested body positions. Pins keep the interface on return.
				delete(state.bindings, obj)
			}
		}
	}
	state, _ = state.normalize()
	key := state.key(false)
	points := app.points[pc]
	if points == nil {
		points = map[string]*workItem{}
		app.points[pc] = points
	}
	if item := points[key]; item != nil {
		if item.state.merge(state) {
			c.schedule(item)
		}
		return
	}
	item := &workItem{c, app, pc, state}
	points[key] = item
	c.schedule(item)
}

func (w *workItem) advance(s *flow) {
	for _, pc := range w.pc.next {
		w.reach(w.app, pc, s.fork())
	}
}

func (c *census) apply(b *body, input *flow, seed bool) *application {
	key := applicationKey{b, input.key(true), seed}
	if app := c.applications[key]; app != nil {
		return app
	}
	app := &application{key: key, points: map[*step]map[string]*workItem{}, returns: map[string]*flow{}, subscribers: map[*workItem]bool{}}
	c.applications[key] = app
	start := input.fork()
	args := start.results
	start.results = nil
	for id := 1; id <= input.next; id++ {
		start.pins = append(start.pins, id)
	}
	if b.sig != nil {
		for i := 0; i < b.sig.Params().Len(); i++ {
			p := b.sig.Params().At(i)
			if p.Name() == "" || p.Name() == "_" || !tracked(p.Type()) {
				continue
			}
			var d datum
			if i < len(args) {
				d = args[i]
				if isString(p.Type()) {
					d = joined(d, datum{facts: []*node{c.unprovenArgument(p)}})
				}
			} else if seed || !b.literal {
				n := c.shared(c.params, p)
				d = sharedValue(n, p.Type())
			}
			start.bind(p, d, c.captured[p], true)
		}
		for i := 0; i < b.sig.Results().Len(); i++ {
			r := b.sig.Results().At(i)
			if r.Name() != "" && tracked(r.Type()) {
				start.bind(r, c.zero(r.Type(), r.Pos()), c.captured[r], true)
			}
		}
	}
	c.reach(app, b.entry, start)
	return app
}

func (c *census) solve() {
	drain := func() {
		for len(c.queue) > 0 {
			w := c.queue[0]
			c.queue[0] = nil
			c.queue = c.queue[1:]
			delete(c.pending, w)
			s := w.state.fork()
			if w.pc.run != nil {
				w.pc.run(w, s)
			} else {
				if w.pc.transfer != nil {
					w.pc.transfer(w, s)
				}
				w.advance(s)
			}
		}
	}
	drain()
	// Known callees and returned slots settle before a missing target becomes
	// uncertainty. New summaries still wake existing continuations in this phase.
	c.unresolved = true
	for w := range c.waiting {
		c.schedule(w)
	}
	c.waiting = nil
	drain()
}

func (w *workItem) complete(s *flow) {
	w.publish(s)
	if w.app.key.seed {
		for _, d := range s.results {
			w.observe(s, d)
		}
		return
	}
	out := newFlow()
	out.cells = s.cells
	out.pins = s.pins
	out.escapes = s.escapes
	out.results = s.results
	out, _ = out.normalize()
	key := out.key(false)
	if previous := w.app.returns[key]; previous != nil {
		if !previous.merge(out) {
			return
		}
	} else {
		w.app.returns[key] = out
	}
	for reader := range w.app.subscribers {
		w.schedule(reader)
	}
}

func sharedValue(n *node, t types.Type) datum {
	if isFunction(t) {
		return datum{links: []*node{n}}
	}
	return datum{facts: []*node{n}}
}

// Copy an interface into a caller. Only pinned input cells can refer to
// existing storage. A folded interface cell can refer to several caller cells.
func (s *flow) importInterface(from *flow, actual map[int][]int) func(int) int {
	ids := map[int]int{0: 0}
	for id, matches := range actual {
		if len(matches) == 1 {
			target := matches[0]
			v := from.cells[id]
			// A summary tail may point at several actual locations even
			// when its primary input pin maps to one exact cell.
			if !v.tail || s.cells[target].tail || len(v.aliases) == 0 {
				ids[id] = target
			}
		}
	}
	for id := 1; id <= from.next; id++ {
		if ids[id] != 0 {
			continue
		}
		v := from.cells[id]
		ids[id] = s.allocate(cell{object: v.object, tail: v.tail})
	}
	rename := func(id int) int { return ids[id] }
	for id := 1; id <= from.next; id++ {
		v := from.cells[id]
		v.value = mapDatum(v.value, rename)
		v.aliases = slices.Clone(v.aliases)
		for i, target := range v.aliases {
			v.aliases[i] = rename(target)
		}
		if matches := actual[id]; len(matches) > 0 {
			for _, target := range matches {
				before := s.cells[target]
				// Preserve the census's conservative union across call writes, while
				// an assignment inside the callee still overwrites a definite cell.
				next := v.value
				if !isFunction(before.object.Type()) || before.tail || v.tail || len(matches) > 1 {
					next = joined(before.value, v.value)
				}
				before.value = next
				before.escaped = before.escaped || v.escaped
				if before.tail && len(v.aliases) != 0 {
					before.aliases = append(slices.Clone(before.aliases), v.aliases...)
					slices.Sort(before.aliases)
					before.aliases = slices.DeleteFunc(slices.Compact(before.aliases), func(id int) bool { return id == target })
				}
				s.cells[target] = before
			}
			if len(matches) == 1 && ids[id] == matches[0] {
				continue
			}
			v.aliases = append(v.aliases, matches...)
		}
		s.cells[ids[id]] = v
	}
	return rename
}

func (w *workItem) publish(s *flow) {
	for site, d := range s.escapes {
		// Observe escaped bodies without writing back to the escaping path.
		w.observe(s, d)
		if shared := w.escapeSites[site]; shared != nil {
			for _, fn := range d.funcs {
				input, _ := project(s, fn, nil)
				caps := make([]int, len(fn.body.free))
				for i, obj := range fn.body.free {
					caps[i] = input.bindings[obj]
				}
				f := fn
				f.captures = caps
				input.bindings = map[types.Object]int{}
				input.results = []datum{{funcs: []callable{f}}}
				capsule, _ := input.normalize()
				key := capsule.key(true)
				if w.exports[shared] == nil {
					w.exports[shared] = map[string]*flow{}
				}
				if w.exports[shared][key] != nil {
					continue
				}
				w.exports[shared][key] = capsule
				for waiting := range w.readers[shared] {
					w.schedule(waiting)
				}
			}
		}
	}
}

func (w *workItem) observe(s *flow, d datum) {
	for _, fn := range d.funcs {
		input, _ := project(s, fn, d.slots)
		w.apply(fn.body, input, true)
	}
}

func (w *workItem) candidates(s *flow, value datum) ([]callable, bool) {
	if len(value.links) == 0 {
		return value.funcs, len(value.facts) > 0
	}
	fns := slices.Clone(value.funcs)
	missing := false
	loaded := map[*flow]bool{}
	var visit func(*node, map[*node]bool) bool
	visit = func(n *node, seen map[*node]bool) bool {
		if seen[n] {
			return false
		}
		seen[n] = true
		if w.readers[n] == nil {
			w.readers[n] = map[*workItem]bool{}
		}
		w.readers[n][w] = true
		resolved := w.inputs[n]
		for _, snapshot := range w.exports[n] {
			resolved = true
			if !loaded[snapshot] {
				loaded[snapshot] = true
				rename := s.importInterface(snapshot, nil)
				d := mapDatum(snapshot.results[0], rename)
				fns = append(fns, d.funcs...)
			}
		}
		for edge := range n.edges {
			resolved = visit(edge, seen) || resolved
		}
		for _, v := range n.values {
			missing = missing || v.unknown
		}
		return resolved
	}
	for _, n := range value.links {
		if !visit(n, map[*node]bool{}) {
			missing = true
		}
	}
	return fns, missing || len(value.facts) > 0
}

type invocation struct {
	fun, output  int
	args         []int
	argPositions []token.Pos
	resultTypes  []types.Type
	funType      types.Type
	pos          token.Pos
	exprPos      token.Pos
	reported     bool
	sync         bool
	groups       []int
	discard      []int
}

func (call invocation) result(w *workItem, positioned []datum) datum {
	slots := make([]datum, len(call.resultTypes))
	for i, t := range call.resultTypes {
		if isFunction(t) && i < len(positioned) {
			slots[i] = positioned[i]
		} else {
			slots[i] = w.unknown(call.exprPos)
		}
	}
	switch len(slots) {
	case 0:
		return w.unknown(call.exprPos)
	case 1:
		return slots[0]
	default:
		return datum{slots: slots}
	}
}

func (call invocation) resume(w *workItem, s *flow, values []datum) {
	s.temps[call.output] = call.result(w, values)
	s.forget(call.discard)
	w.advance(s)
}

func (call *invocation) run(w *workItem, s *flow) {
	fun := s.temps[call.fun]
	args := make([]datum, len(call.args))
	for i, k := range call.args {
		args[i] = s.temps[k]
	}
	if len(args) == 1 && len(args[0].slots) > 1 {
		args = args[0].slots
	}
	candidates, missing := w.candidates(s, fun)
	for _, fn := range candidates {
		argv := args
		if fn.receiver && len(argv) > 0 {
			argv = argv[1:]
		}
		trackedArgs := make([]datum, fn.body.sig.Params().Len())
		for i := 0; i < len(trackedArgs) && i < len(argv); i++ {
			p := fn.body.sig.Params().At(i)
			if !tracked(p.Type()) {
				continue
			}
			trackedArgs[i] = argv[i]
			param := w.shared(w.params, p)
			if isString(p.Type()) {
				for _, n := range argv[i].facts {
					w.link(param, n)
				}
			} else if !w.inputs[param] {
				w.inputs[param] = true
				for waiting := range w.readers[param] {
					w.schedule(waiting)
				}
			}
		}
		if len(fn.captures) == 0 && !callableInterface(fn.body.sig) {
			// A body without callable inputs/results or captures uses the
			// shared parameter graph. No synchronous cell can reach it.
			w.apply(fn.body, newFlow(), true)
			call.resume(w, s.fork(), nil)
			continue
		}
		in, rename := project(s, fn, trackedArgs)
		app := w.apply(fn.body, in, false)
		if !call.sync {
			next := s.fork()
			if in.next != 0 {
				// A detached invocation can read later cell versions, but
				// its argument expressions have already produced their values.
				next.escapes[call.fun] = datum{funcs: []callable{fn}, slots: trackedArgs}
			}
			call.resume(w, next, nil)
			continue
		}
		if in.next == 0 && !call.returnsCallable() {
			call.resume(w, s.fork(), nil)
			continue
		}
		app.subscribers[w] = true
		for _, out := range app.returns {
			actual := map[int][]int{}
			for caller, callee := range rename {
				if callee != 0 {
					actual[out.pins[callee-1]] = append(actual[out.pins[callee-1]], caller)
				}
			}
			next := s.fork()
			restore := next.importInterface(out, actual)
			for _, ids := range actual {
				for _, id := range ids {
					before, after := s.readCell(id), next.readCell(id)
					effect, gains := union(before, after)
					_, losses := union(after, before)
					if gains || losses {
						next.operandEffect(call.groups, id, effect)
					}
				}
			}
			for site, d := range out.escapes {
				next.escapes[site] = mapDatum(d, restore)
			}
			w.publish(next)
			values := make([]datum, len(out.results))
			for i, v := range out.results {
				values[i] = mapDatum(v, restore)
			}
			call.resume(w, next, values)
		}
	}
	if missing || len(candidates) == 0 && len(fun.links) == 0 {
		if w.unresolved {
			if !call.reported {
				w.unresolvedCall(*call, len(args))
				call.reported = true
			}
		} else {
			w.waiting[w] = true
			if len(fun.facts) == 0 {
				return
			}
		}
		retained := false
		for _, slot := range call.args {
			arg := s.temps[slot]
			positions := arg.slots
			if len(positions) == 0 {
				positions = []datum{arg}
			}
			var callbacks datum
			for _, pos := range positions {
				for _, fn := range pos.funcs {
					if len(fn.captures) == 0 {
						w.apply(fn.body, newFlow(), true)
					} else {
						callbacks.funcs = append(callbacks.funcs, fn)
					}
				}
			}
			if len(callbacks.funcs) != 0 {
				// An unresolved callee may retain a callback. Reuse its
				// operand slot as an escape root, without granting writeback.
				retained = true
				s.escapes[slot] = callbacks
			}
		}
		if retained {
			w.publish(s)
		}
		call.resume(w, s, nil)
	}
}

// A specialized application keeps its own known argument values. Only the
// existing signature-bounded uncertainty is shared with every application.
func (c *census) unprovenArgument(p *types.Var) *node {
	n := c.shared(c.params, p)
	if n.unknownInput == nil {
		n.unknownInput = &node{id: c.id(), edges: map[*node]bool{}}
	}
	return n.unknownInput
}

func (c *census) unresolvedCall(call invocation, count int) {
	if call.funType == nil || count == 0 {
		return
	}
	sig, ok := call.funType.Underlying().(*types.Signature)
	if !ok {
		return
	}
	hasString := false
	for i := 0; i < sig.Params().Len(); i++ {
		hasString = hasString || isString(sig.Params().At(i).Type())
	}
	if !hasString {
		return
	}
	for candidate := range c.bodies {
		offset := 0
		if !types.Identical(sig, candidate) {
			recv := candidate.Recv()
			if recv == nil || sig.Params().Len() != candidate.Params().Len()+1 {
				continue
			}
			params := []*types.Var{recv}
			for i := 0; i < candidate.Params().Len(); i++ {
				params = append(params, candidate.Params().At(i))
			}
			expression := types.NewSignatureType(nil, nil, nil, types.NewTuple(params...), candidate.Results(), candidate.Variadic())
			if !types.Identical(sig, expression) {
				continue
			}
			offset = 1
		}
		for i := 0; i < candidate.Params().Len() && i+offset < count; i++ {
			p := candidate.Params().At(i)
			if !isString(p.Type()) {
				continue
			}
			pos := call.pos
			if offset > 0 && i+offset < len(call.argPositions) {
				pos = call.argPositions[i+offset]
			}
			marker := c.unknown(pos).facts[0]
			c.link(c.shared(c.params, p), marker)
			c.link(c.unprovenArgument(p), marker)
		}
	}
}

func callableInterface(sig *types.Signature) bool {
	for _, tuple := range []*types.Tuple{sig.Params(), sig.Results()} {
		for i := 0; i < tuple.Len(); i++ {
			if isFunction(tuple.At(i).Type()) {
				return true
			}
		}
	}
	return false
}

func (call invocation) returnsCallable() bool {
	for _, t := range call.resultTypes {
		if isFunction(t) {
			return true
		}
	}
	return false
}
