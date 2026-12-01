package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
)

// Operand groups retain ordinary reads that Go permits to float across
// sibling calls. Closing a group removes those read references. A copy
// committed later holds only the evaluated value, not a live cell.
type operands struct {
	id     int
	temps  []int
	fields []fieldWrite
	parent *operands
}

type fieldWrite struct {
	site, slot int
	target     *node
}

func (b *recording) beginOperands() *operands {
	g := &operands{id: b.id(), parent: b.group}
	b.group = g
	return g
}

func (b *recording) endOperands(g *operands) {
	b.group = g.parent
	b.emit(func(w *workItem, s *flow) {
		for _, d := range g.fields {
			w.writeShared(s, d.site, d.target, s.temps[d.slot])
		}
		for k, r := range s.reads {
			if r.group == g.id {
				delete(s.reads, k)
			}
		}
		for k := range s.effects {
			if k[0] == g.id {
				delete(s.effects, k)
			}
		}
	})
}

func (s *flow) forget(slots []int) {
	for _, i := range slots {
		delete(s.temps, i)
		delete(s.reads, i)
	}
}

func (s *flow) operandEffect(groups []int, id int, v datum) {
	for _, g := range groups {
		key := [2]int{g, id}
		s.effects[key] = joined(s.effects[key], v)
	}
	for slot, r := range s.reads {
		if r.cell == id && r.cell != 0 {
			s.temps[slot] = joined(s.temps[slot], v)
		}
	}
}

func (b *recording) read(id int, obj types.Object, pos token.Pos) {
	group := b.group.id
	unknown := b.unknown(pos)
	b.emit(func(_ *workItem, s *flow) {
		v, ok := s.read(obj)
		if !ok {
			v = unknown
		}
		if cell := s.bindings[obj]; cell != 0 {
			v = joined(v, s.effects[[2]int{group, cell}])
			s.reads[id] = floatingRead{group, cell}
		}
		s.temps[id] = v
	})
}

// assignmentTarget represents a destination already evaluated on this edge.
type assignmentTarget struct {
	pos                   token.Pos
	object                types.Object
	field                 *node
	read                  int
	site                  int
	boxed, fresh, tracked bool
}

func (b *recording) destination(lhs ast.Expr) assignmentTarget {
	lhs = ast.Unparen(lhs)
	d := assignmentTarget{pos: lhs.Pos(), tracked: tracked(b.info.TypeOf(lhs))}
	if id, ok := lhs.(*ast.Ident); ok {
		// A simple destination has no evaluation effects.
		if id.Name == "_" {
			d.tracked = false
			return d
		}
		d.object = b.object(id)
		d.fresh = b.info.Defs[id] != nil
	} else {
		d.read = b.expr(lhs)
		switch lhs := lhs.(type) {
		case *ast.SelectorExpr:
			if sel := b.info.Selections[lhs]; sel != nil && sel.Kind() == types.FieldVal && d.tracked {
				d.field = b.field(sel.Obj())
			} else if obj := b.info.Uses[lhs.Sel]; isGlobalVariable(obj) && b.packages[obj.Pkg().Path()] != nil {
				d.object = obj
			}
		}
	}
	if !d.tracked {
		return d
	}
	if obj := d.object; obj != nil {
		if isGlobalVariable(obj) {
			d.field = b.shared(b.globals, obj)
			d.object = nil
		} else {
			d.boxed = b.captured[obj]
		}
	}
	if d.field != nil {
		d.site = b.escapeSite(d.field)
	}
	return d
}

func (b *recording) destinations(xs []ast.Expr) []assignmentTarget {
	ds := make([]assignmentTarget, len(xs))
	for i, e := range xs {
		ds[i] = b.destination(e)
	}
	return ds
}

func (b *recording) escapeSite(n *node) int {
	id := b.id()
	b.escapeSites[id] = n
	return id
}

func (w *workItem) writeShared(s *flow, site int, n *node, d datum) {
	for _, v := range d.facts {
		w.link(n, v)
	}
	for _, f := range d.links {
		w.link(n, f)
	}
	if len(d.funcs) > 0 {
		s.escapes[site] = d
	} else {
		delete(s.escapes, site)
	}
}

func (b *recording) writes(ds []assignmentTarget, xs []int, defaults []datum, compound bool) {
	jump := b.jump
	b.emit(func(w *workItem, s *flow) {
		values := make([]datum, len(xs))
		for i, id := range xs {
			values[i] = s.temps[id]
		}
		if len(ds) > 1 && len(values) == 1 && len(values[0].slots) == len(ds) {
			values = values[0].slots
		}
		for i, d := range ds {
			if !d.tracked {
				continue
			}
			var v datum
			switch {
			case compound:
				v = w.unknown(d.pos)
			case i < len(values):
				v = values[i]
			case i < len(defaults):
				v = defaults[i]
			default:
				v = w.unknown(d.pos)
			}
			if jump.IsValid() {
				v = joined(v, w.unknown(jump))
			}
			switch {
			case d.object != nil:
				s.bind(d.object, v, d.boxed, d.fresh)
			case d.field != nil:
				w.writeShared(s, d.site, d.field, v)
			default:
				// Indirect writes can invalidate a modeled shared dependency, but do
				// not evaluate the destination twice.
				for _, n := range s.temps[d.read].facts {
					if n.edges != nil {
						w.link(n, w.unknown(d.pos).facts[0])
					}
				}
			}
		}
		w.publish(s)
	})
}

func (c *census) zero(t types.Type, pos token.Pos) datum {
	if isString(t) {
		return c.constant(value{pos: pos})
	}
	return c.unknown(pos)
}

func tracked(t types.Type) bool { return isString(t) || isFunction(t) }

func isGlobalVariable(obj types.Object) bool {
	_, ok := obj.(*types.Var)
	return ok && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}
