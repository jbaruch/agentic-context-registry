package codecensus

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
)

func (b *recording) temp() int {
	id := b.id()
	b.group.temps = append(b.group.temps, id)
	return id
}

func (b *recording) put(d datum) int {
	id := b.temp()
	b.emit(func(_ *workItem, s *flow) { s.temps[id] = d })
	return id
}

func (b *recording) expressions(es []ast.Expr) []int {
	slots := make([]int, len(es))
	for i, e := range es {
		slots[i] = b.expr(e)
	}
	return slots
}

func (b *recording) expr(e ast.Expr) int {
	if e == nil {
		return 0
	}
	if tv := b.info.Types[e]; tv.Value != nil && tv.Value.Kind() == constant.String {
		return b.put(b.constant(value{text: constant.StringVal(tv.Value), pos: e.Pos()}))
	}
	switch e := e.(type) {
	case *ast.Ident:
		obj := b.object(e)
		if f, ok := obj.(*types.Func); ok && b.funcs[f] != nil {
			return b.put(datum{funcs: []callable{{body: b.funcs[f]}}})
		}
		if tracked(b.info.TypeOf(e)) {
			if isGlobalVariable(obj) && b.packages[obj.Pkg().Path()] != nil {
				return b.put(sharedValue(b.shared(b.globals, obj), obj.Type()))
			}
			if _, ok := obj.(*types.Var); ok {
				id := b.temp()
				b.read(id, obj, e.Pos())
				return id
			}
		}
	case *ast.ParenExpr:
		return b.expr(e.X)
	case *ast.SelectorExpr:
		b.expr(e.X)
		sel := b.info.Selections[e]
		if sel != nil && sel.Kind() == types.FieldVal && tracked(sel.Obj().Type()) {
			return b.put(sharedValue(b.field(sel.Obj()), sel.Obj().Type()))
		}
		obj := b.info.Uses[e.Sel]
		if f, ok := obj.(*types.Func); ok && b.funcs[f] != nil {
			return b.put(datum{funcs: []callable{{body: b.funcs[f], receiver: sel != nil && sel.Kind() == types.MethodExpr}}})
		}
		if isGlobalVariable(obj) && tracked(obj.Type()) && b.packages[obj.Pkg().Path()] != nil {
			return b.put(sharedValue(b.shared(b.globals, obj), obj.Type()))
		}
	case *ast.CallExpr:
		if b.info.Types[e.Fun].IsType() && len(e.Args) == 1 {
			arg := b.expr(e.Args[0])
			dst, src := b.info.TypeOf(e), b.info.TypeOf(e.Args[0])
			if isString(dst) && isString(src) || isFunction(dst) && isFunction(src) {
				return arg
			}
			b.emit(func(w *workItem, _ *flow) {
				w.convertFields(dst, src, false, map[[2]types.Type]bool{})
			})
		} else {
			return b.call(e, true)
		}
	case *ast.CompositeLit:
		st, structType := b.info.TypeOf(e).Underlying().(*types.Struct)
		written := map[*types.Var]bool{}
		for i, element := range e.Elts {
			rhs := element
			var field *types.Var
			if kv, keyed := element.(*ast.KeyValueExpr); keyed {
				rhs = kv.Value
				if structType {
					if id, ok := kv.Key.(*ast.Ident); ok {
						field, _ = b.info.Uses[id].(*types.Var)
					}
				} else {
					b.expr(kv.Key)
				}
			} else if structType && i < st.NumFields() {
				field = st.Field(i)
			}
			slot := b.expr(rhs)
			written[field] = true
			if field != nil && tracked(field.Type()) {
				b.compositeField(field, slot)
			}
		}
		if structType {
			for i := 0; i < st.NumFields(); i++ {
				f := st.Field(i)
				if !written[f] && isString(f.Type()) {
					b.compositeField(f, b.put(b.zero(f.Type(), e.Pos())))
				}
			}
		}
	case *ast.UnaryExpr:
		if e.Op == token.AND && isString(b.info.TypeOf(e.X)) {
			d := b.destination(e.X)
			id := d.read
			if d.object != nil {
				id = b.temp()
				b.read(id, d.object, e.X.Pos())
			}
			groups := b.operandGroups()
			b.emit(func(w *workItem, s *flow) {
				unknown := w.unknown(e.Pos())
				if cell := s.bindings[d.object]; cell != 0 {
					v := s.cells[cell]
					v.escaped = true
					v.value = joined(v.value, unknown)
					s.cells[cell] = v
					s.operandEffect(groups, cell, v.value)
				} else if d.field != nil {
					w.link(d.field, unknown.facts[0])
				}
				w.publish(s)
			})
			if id != 0 {
				return id
			}
		} else if slot := b.expr(e.X); slot != 0 {
			return slot
		}
	case *ast.BinaryExpr:
		if e.Op == token.LAND || e.Op == token.LOR {
			join := &step{}
			b.logical(e, join, join)
			b.tail = join
			return 0 // Boolean results aren't tracked as data.
		}
		b.expr(e.X)
		b.expr(e.Y)
	case *ast.IndexExpr:
		b.expr(e.X)
		b.expr(e.Index)
	case *ast.IndexListExpr:
		b.expr(e.X)
	case *ast.SliceExpr:
		b.expr(e.X)
		b.expr(e.Low)
		b.expr(e.High)
		b.expr(e.Max)
	case *ast.StarExpr:
		if slot := b.expr(e.X); slot != 0 {
			return slot
		}
	case *ast.TypeAssertExpr:
		b.expr(e.X)
	case *ast.FuncLit:
		body := b.literals[e]
		id := b.temp()
		b.emit(func(w *workItem, s *flow) {
			captures := make([]int, len(body.free))
			for i, obj := range body.free {
				captures[i] = s.bindings[obj]
			}
			d := datum{funcs: []callable{{body: body, captures: captures}}}
			s.temps[id] = d
			if body.observeFormation {
				w.observe(s, d)
			}
		})
		return id
	case *ast.KeyValueExpr:
		b.expr(e.Key)
		b.expr(e.Value)
	}
	_, tuple := b.info.TypeOf(e).(*types.Tuple)
	if tracked(b.info.TypeOf(e)) || tuple || b.info.Types[e].IsBuiltin() {
		return b.put(b.unknown(e.Pos()))
	}
	return 0
}

// Keep the outcomes separate until no enclosing logical operator needs them.
// Only the edge that needs the right operand enters its recorded steps.
func (b *recording) logical(e ast.Expr, yes, no *step) {
	if v := b.info.Types[e].Value; v != nil && v.Kind() == constant.Bool {
		if !constant.BoolVal(v) {
			yes = no
		}
		b.tail.next = append(b.tail.next, yes)
		return
	}
	switch e := ast.Unparen(e).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			b.logical(e.X, no, yes)
			return
		}
	case *ast.BinaryExpr:
		if e.Op == token.LAND || e.Op == token.LOR {
			rhs := b.segment(token.NoPos, nil, func() { b.logical(e.Y, yes, no) })
			if e.Op == token.LAND {
				b.logical(e.X, rhs, no)
			} else {
				b.logical(e.X, yes, rhs)
			}
			return
		}
	}
	b.evaluate(e)
	b.tail.next = append(b.tail.next, yes)
	if no != yes {
		b.tail.next = append(b.tail.next, no)
	}
}

func (b *recording) compositeField(f *types.Var, slot int) {
	n := b.field(f)
	b.group.fields = append(b.group.fields, fieldWrite{b.escapeSite(n), slot, n})
}

func (b *recording) call(e *ast.CallExpr, sync bool) int {
	output := b.temp()
	group := b.beginOperands()
	fun := b.expr(e.Fun)
	args := b.expressions(e.Args)
	b.endOperands(group)
	call := invocation{fun: fun, output: output, args: args, sync: sync, discard: group.temps, funType: b.info.TypeOf(e.Fun), pos: e.Pos(), exprPos: e.Pos()}
	call.argPositions = make([]token.Pos, len(e.Args))
	for i, arg := range e.Args {
		call.argPositions[i] = arg.Pos()
	}
	for _, arg := range e.Args {
		if isString(b.info.TypeOf(arg)) {
			call.pos = arg.Pos()
			break
		}
	}
	switch result := b.info.TypeOf(e).(type) {
	case *types.Tuple:
		for i := 0; i < result.Len(); i++ {
			call.resultTypes = append(call.resultTypes, result.At(i).Type())
		}
	case nil:
	default:
		call.resultTypes = []types.Type{result}
	}
	call.groups = b.operandGroups()
	b.append(&step{run: call.run})
	return output
}

func (b *recording) operandGroups() []int {
	var groups []int
	for g := b.group; g != nil; g = g.parent {
		groups = append(groups, g.id)
	}
	return groups
}
