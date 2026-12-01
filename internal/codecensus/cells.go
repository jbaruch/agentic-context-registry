package codecensus

import (
	"cmp"
	"go/types"
	"maps"
	"slices"
	"strconv"
)

// A callable stores cells, not the reaching values observed at formation.
type callable struct {
	body     *body
	receiver bool  // a method expression takes its receiver in the argument list
	captures []int // in body.free order
}

type datum struct {
	facts []*node
	funcs []callable
	links []*node // shared callable destinations
	slots []datum
}

func callableOrder(a, b callable) int {
	if k := cmp.Compare(a.body.id, b.body.id); k != 0 {
		return k
	}
	if a.receiver != b.receiver {
		if a.receiver {
			return 1
		}
		return -1
	}
	return slices.Compare(a.captures, b.captures)
}

func union(a, b datum) (datum, bool) {
	changed := false
	for _, n := range b.facts {
		if !slices.Contains(a.facts, n) {
			if !changed {
				a.facts = slices.Clone(a.facts)
			}
			changed = true
			a.facts = append(a.facts, n)
		}
	}
	if len(b.links) != 0 {
		for _, n := range b.links {
			if !slices.Contains(a.links, n) {
				a.links = append(slices.Clone(a.links), n)
				changed = true
			}
		}
	}
	for _, fn := range b.funcs {
		if !slices.ContainsFunc(a.funcs, func(f callable) bool { return callableOrder(fn, f) == 0 }) {
			a.funcs = append(slices.Clone(a.funcs), fn)
			changed = true
		}
	}
	if len(a.slots) < len(b.slots) {
		a.slots = append(slices.Clone(a.slots), make([]datum, len(b.slots)-len(a.slots))...)
		changed = true
	}
	for i, d := range b.slots {
		if next, more := union(a.slots[i], d); more {
			a.slots = slices.Clone(a.slots)
			a.slots[i] = next
			changed = true
		}
	}
	return a, changed
}

func joined(a, b datum) datum { d, _ := union(a, b); return d }

type cell struct {
	object  types.Object
	value   datum
	escaped bool // its address was taken
	tail    bool
	aliases []int
}

type floatingRead struct {
	group, cell int
}

type flow struct {
	locals   map[types.Object]datum
	bindings map[types.Object]int
	cells    map[int]cell
	temps    map[int]datum
	reads    map[int]floatingRead
	effects  map[[2]int]datum // operand group and cell
	escapes  map[int]datum    // latest value at each shared write/escape site
	pins     []int            // incoming cells, in application interface order
	results  []datum
	next     int
}

func newFlow() *flow {
	return &flow{
		locals: map[types.Object]datum{}, bindings: map[types.Object]int{}, cells: map[int]cell{},
		temps: map[int]datum{}, reads: map[int]floatingRead{}, effects: map[[2]int]datum{}, escapes: map[int]datum{},
	}
}

func (s *flow) fork() *flow {
	return &flow{
		locals: maps.Clone(s.locals), bindings: maps.Clone(s.bindings), cells: maps.Clone(s.cells),
		temps: maps.Clone(s.temps), reads: maps.Clone(s.reads), effects: maps.Clone(s.effects),
		escapes: maps.Clone(s.escapes), pins: s.pins, results: slices.Clone(s.results), next: s.next,
	}
}

func (s *flow) allocate(v cell) int {
	s.next++
	s.cells[s.next] = v
	return s.next
}

func (s *flow) bind(obj types.Object, v datum, boxed, fresh bool) {
	if !boxed {
		s.locals[obj] = v
		return
	}
	if id := s.bindings[obj]; id != 0 && !fresh {
		s.writeCell(id, v, false)
	} else {
		s.bindings[obj] = s.allocate(cell{object: obj, value: v})
	}
}

func (s *flow) read(obj types.Object) (datum, bool) {
	if id := s.bindings[obj]; id != 0 {
		return s.readCell(id), true
	}
	v, ok := s.locals[obj]
	return v, ok
}

// Tails retain outgoing aliases without equating their exact targets.
func (s *flow) readCell(id int) datum {
	if len(s.cells[id].aliases) == 0 {
		return s.cells[id].value
	}
	var result datum
	s.visitAliases(id, func(id int) { result = joined(result, s.cells[id].value) })
	return result
}

func (s *flow) visitAliases(id int, visit func(int)) {
	seen := map[int]bool{}
	var walk func(int)
	walk = func(id int) {
		if seen[id] {
			return
		}
		seen[id] = true
		visit(id)
		for _, target := range s.cells[id].aliases {
			walk(target)
		}
	}
	walk(id)
}

func (s *flow) writeCell(id int, v datum, weak bool) {
	current := s.cells[id]
	if !weak && !current.escaped && !current.tail {
		current.value = v
		s.cells[id] = current
		return
	}
	s.visitAliases(id, func(id int) {
		current := s.cells[id]
		current.value = joined(current.value, v)
		s.cells[id] = current
	})
}

func orderedObjects[V any](m map[types.Object]V) []types.Object {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b types.Object) int {
		if n := cmp.Compare(a.Pos(), b.Pos()); n != 0 {
			return n
		}
		if a.Parent() != nil && b.Parent() != nil {
			if n := cmp.Compare(a.Parent().Pos(), b.Parent().Pos()); n != 0 {
				return n
			}
			if n := cmp.Compare(a.Parent().End(), b.Parent().End()); n != 0 {
				return n
			}
		}
		return cmp.Compare(a.Name(), b.Name())
	})
	return keys
}

type captureEdge struct {
	body  *body
	index int
}

func mapDatum(v datum, cellID func(int) int) datum {
	if len(v.funcs) != 0 {
		v.funcs = slices.Clone(v.funcs)
		for i, f := range v.funcs {
			f.captures = slices.Clone(f.captures)
			for j, id := range f.captures {
				f.captures[j] = cellID(id)
			}
			v.funcs[i] = f
		}
		slices.SortFunc(v.funcs, callableOrder)
		v.funcs = slices.CompactFunc(v.funcs, func(a, b callable) bool { return callableOrder(a, b) == 0 })
	}
	if len(v.slots) != 0 {
		v.slots = slices.Clone(v.slots)
		for i, d := range v.slots {
			v.slots[i] = mapDatum(d, cellID)
		}
	}
	return v
}

// Normalize from ordered, labeled roots. First find all cells with a
// nonrepeating capture path. A repeated edge cannot hide a cell that another
// root can still name exactly. Only cells not named by any such path go into
// declaration tails. Edges to exact cells remain edges, not equivalences.
func (s *flow) normalize() (*flow, map[int]int) {
	if len(s.cells) == 0 {
		return s, nil
	}
	out := newFlow()
	exact := map[int]bool{}
	var mark func(int, map[captureEdge]bool, map[int]bool)
	var visit func(datum, func(captureEdge, int))
	visit = func(v datum, edge func(captureEdge, int)) {
		for _, f := range v.funcs {
			for i, id := range f.captures {
				edge(captureEdge{f.body, i}, id)
			}
		}
		for _, d := range v.slots {
			visit(d, edge)
		}
	}
	mark = func(id int, labels map[captureEdge]bool, path map[int]bool) {
		if id == 0 || path[id] {
			return
		}
		v := s.cells[id]
		if !v.tail {
			exact[id] = true
		}
		path[id] = true
		visit(v.value, func(label captureEdge, target int) {
			if !labels[label] {
				labels[label] = true
				mark(target, labels, path)
				delete(labels, label)
			}
		})
		delete(path, id)
	}
	bindings, locals := orderedObjects(s.bindings), orderedObjects(s.locals)
	temps, reads := slices.Sorted(maps.Keys(s.temps)), slices.Sorted(maps.Keys(s.reads))
	escapes := slices.Sorted(maps.Keys(s.escapes))
	effectKeys := slices.Collect(maps.Keys(s.effects))
	slices.SortFunc(effectKeys, func(a, b [2]int) int {
		if n := cmp.Compare(a[0], b[0]); n != 0 {
			return n
		}
		return cmp.Compare(a[1], b[1])
	})
	root := func(id int) { mark(id, map[captureEdge]bool{}, map[int]bool{}) }
	rootDatum := func(d datum) {
		visit(d, func(label captureEdge, id int) { mark(id, map[captureEdge]bool{label: true}, map[int]bool{}) })
	}
	for _, obj := range bindings {
		root(s.bindings[obj])
	}
	for _, id := range s.pins {
		root(id)
	}
	for _, obj := range locals {
		rootDatum(s.locals[obj])
	}
	for _, k := range temps {
		rootDatum(s.temps[k])
	}
	for _, k := range reads {
		root(s.reads[k].cell)
	}
	for _, k := range escapes {
		rootDatum(s.escapes[k])
	}
	for _, d := range s.results {
		rootDatum(d)
	}
	for _, k := range effectKeys {
		root(k[1])
		rootDatum(s.effects[k])
	}

	rename := map[int]int{0: 0}
	tails := map[types.Object]int{}
	var order []int
	reserve := func(id int) int {
		if next, seen := rename[id]; seen {
			return next
		}
		v := s.cells[id]
		next := 0
		if v.tail || !exact[id] {
			v.tail = true
			next = tails[v.object]
			if next == 0 {
				next = out.allocate(cell{object: v.object, tail: true})
				tails[v.object] = next
			}
		} else {
			next = out.allocate(cell{object: v.object})
		}
		rename[id] = next
		order = append(order, id)
		return next
	}
	// Reserve direct cell roots first, then traverse callable slots, then edges.
	for _, obj := range bindings {
		out.bindings[obj] = reserve(s.bindings[obj])
	}
	for _, id := range s.pins {
		out.pins = append(out.pins, reserve(id))
	}
	for _, obj := range locals {
		out.locals[obj] = mapDatum(s.locals[obj], reserve)
	}
	for _, k := range temps {
		out.temps[k] = mapDatum(s.temps[k], reserve)
	}
	for _, k := range reads {
		r := s.reads[k]
		r.cell = reserve(r.cell)
		out.reads[k] = r
	}
	for _, k := range escapes {
		out.escapes[k] = mapDatum(s.escapes[k], reserve)
	}
	for _, d := range s.results {
		out.results = append(out.results, mapDatum(d, reserve))
	}
	for _, k := range effectKeys {
		key := [2]int{k[0], reserve(k[1])}
		out.effects[key] = joined(out.effects[key], mapDatum(s.effects[k], reserve))
	}
	for i := 0; i < len(order); i++ {
		id := order[i]
		v, to := s.cells[id], rename[id]
		d := mapDatum(v.value, reserve)
		destination := out.cells[to]
		for _, target := range v.aliases {
			if renamed := reserve(target); renamed != to && !slices.Contains(destination.aliases, renamed) {
				destination.aliases = append(destination.aliases, renamed)
			}
		}
		slices.Sort(destination.aliases)
		destination.value = joined(destination.value, d)
		destination.escaped = destination.escaped || v.escaped
		out.cells[to] = destination
	}
	return out, rename
}

// Keys are made only after normalization. String facts may join at a program
// point with the same alias/callable shape, but are part of a call interface.
func (s *flow) key(facts bool) string {
	var key []byte
	put := func(n int) { key = strconv.AppendInt(key, int64(n), 36); key = append(key, ',') }
	objectKey := func(obj types.Object) {
		put(int(obj.Pos()))
		if scope := obj.Parent(); scope != nil {
			put(int(scope.Pos()))
			put(int(scope.End()))
		} else {
			put(0)
			put(0)
		}
	}
	var datumKey func(datum)
	datumKey = func(d datum) {
		put(len(d.funcs))
		for _, f := range d.funcs {
			put(f.body.id)
			if f.receiver {
				put(1)
			} else {
				put(0)
			}
			for _, id := range f.captures {
				put(id)
			}
		}
		ids := func(ns []*node) {
			numbers := make([]int, 0, len(ns))
			for _, n := range ns {
				numbers = append(numbers, n.id)
			}
			slices.Sort(numbers)
			put(len(numbers))
			for _, id := range numbers {
				put(id)
			}
		}
		ids(d.links)
		if facts {
			ids(d.facts)
		}
		put(len(d.slots))
		for _, slot := range d.slots {
			datumKey(slot)
		}
	}
	put(len(s.bindings))
	for _, obj := range orderedObjects(s.bindings) {
		objectKey(obj)
		put(s.bindings[obj])
	}
	put(len(s.locals))
	for _, obj := range orderedObjects(s.locals) {
		objectKey(obj)
		datumKey(s.locals[obj])
	}
	put(len(s.cells))
	for i := 1; i <= s.next; i++ {
		v := s.cells[i]
		objectKey(v.object)
		if v.tail {
			put(1)
		} else {
			put(0)
		}
		if v.escaped {
			put(1)
		} else {
			put(0)
		}
		put(len(v.aliases))
		for _, target := range v.aliases {
			put(target)
		}
		datumKey(v.value)
	}
	put(len(s.temps))
	for _, id := range slices.Sorted(maps.Keys(s.temps)) {
		put(id)
		datumKey(s.temps[id])
	}
	put(len(s.reads))
	for _, id := range slices.Sorted(maps.Keys(s.reads)) {
		r := s.reads[id]
		put(id)
		put(r.group)
		put(r.cell)
	}
	put(len(s.effects))
	for _, group := range slices.Sorted(maps.Keys(s.effectGroups())) {
		put(group)
		for i := 1; i <= s.next; i++ {
			datumKey(s.effects[[2]int{group, i}])
		}
	}
	put(len(s.escapes))
	for _, id := range slices.Sorted(maps.Keys(s.escapes)) {
		put(id)
		datumKey(s.escapes[id])
	}
	put(len(s.pins))
	for _, id := range s.pins {
		put(id)
	}
	put(len(s.results))
	for _, d := range s.results {
		datumKey(d)
	}
	return string(key)
}

func (s *flow) effectGroups() map[int]bool {
	groups := map[int]bool{}
	for k := range s.effects {
		groups[k[0]] = true
	}
	return groups
}

func mergeFacts[K comparable](a, b map[K]datum) bool {
	changed := false
	for k, v := range b {
		if d, more := union(a[k], v); more {
			a[k] = d
			changed = true
		}
	}
	return changed
}

func (s *flow) merge(other *flow) bool {
	changed := mergeFacts(s.locals, other.locals)
	changed = mergeFacts(s.temps, other.temps) || changed
	changed = mergeFacts(s.escapes, other.escapes) || changed
	changed = mergeFacts(s.effects, other.effects) || changed
	for id, v := range other.cells {
		cell := s.cells[id]
		if d, more := union(cell.value, v.value); more {
			cell.value = d
			s.cells[id] = cell
			changed = true
		}
	}
	for i, v := range other.results {
		if d, more := union(s.results[i], v); more {
			s.results[i] = d
			changed = true
		}
	}
	return changed
}

// Exported callables and body applications use the same projection. The
// caller remaps the pins back to its own cells when a result arrives.
func project(s *flow, fn callable, args []datum) (*flow, map[int]int) {
	in := newFlow()
	in.cells = s.cells
	for i, id := range fn.captures {
		if id != 0 {
			in.bindings[fn.body.free[i]] = id
		}
	}
	in.results = args
	return in.normalize()
}
