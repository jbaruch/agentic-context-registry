package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
)

type recording struct {
	*census
	fn     *body
	tail   *step
	group  *operands
	jump   token.Pos // the existing fail-closed diagnostic for unsupported jumps
	labels map[string]*labelTarget
}

type labelTarget struct {
	entry         step
	stop, advance *step
}

type exits struct {
	stop, advance, fall *step
}

type signatureShape struct {
	params, results int
	variadic        bool
}

func shapeOf(sig *types.Signature) signatureShape {
	return signatureShape{sig.Params().Len(), sig.Results().Len(), sig.Variadic()}
}

type bodySignature struct {
	sig        *types.Signature
	firstParam int // method expressions take the receiver before the body's parameters
}

func (c *census) indexSignature(sig *types.Signature, firstParam int) {
	shape := shapeOf(sig)
	c.signatures[shape] = append(c.signatures[shape], bodySignature{sig, firstParam})
}

func (c *census) object(id *ast.Ident) types.Object {
	if obj := c.info.Defs[id]; obj != nil {
		return obj
	}
	return c.info.Uses[id]
}

// Record each body and its free-variable labels once. No application walks
// syntax: all applications of a body share these control and operand steps.
func (c *census) record() {
	syntax := map[*body]*ast.BlockStmt{}
	direct := map[*ast.FuncLit]bool{}
	for _, files := range c.files {
		for _, file := range files {
			ast.Inspect(file, func(n ast.Node) bool {
				switch e := n.(type) {
				case *ast.CallExpr:
					callee := ast.Unparen(e.Fun)
					for {
						conv, ok := callee.(*ast.CallExpr)
						if !ok || len(conv.Args) != 1 || !c.info.Types[conv.Fun].IsType() ||
							!isFunction(c.info.TypeOf(conv)) || !isFunction(c.info.TypeOf(conv.Args[0])) {
							break
						}
						callee = ast.Unparen(conv.Args[0])
					}
					if lit, ok := callee.(*ast.FuncLit); ok {
						direct[lit] = true
					}
				case *ast.FuncDecl:
					f := c.info.Defs[e.Name].(*types.Func)
					if e.Body != nil {
						b := &body{id: c.id(), sig: f.Type().(*types.Signature)}
						c.funcs[f] = b
						syntax[b] = e.Body
					}
				case *ast.FuncLit:
					b := &body{id: c.id(), sig: c.info.TypeOf(e).(*types.Signature), literal: true}
					free := map[types.Object]bool{}
					ast.Inspect(e.Body, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok {
							if v, ok := c.info.Uses[id].(*types.Var); ok && !v.IsField() && v.Pos() < e.Pos() && !isGlobalVariable(v) && tracked(v.Type()) {
								free[v] = true
								c.captured[v] = true
							}
						}
						return true
					})
					b.free = orderedObjects(free)
					c.literals[e] = b
					syntax[b] = e.Body
				case *ast.UnaryExpr:
					if id, ok := ast.Unparen(e.X).(*ast.Ident); ok && e.Op == token.AND {
						if obj, ok := c.info.Uses[id].(*types.Var); ok && !isGlobalVariable(obj) && isString(obj.Type()) {
							c.captured[obj] = true
						}
					}
				}
				return true
			})
		}
	}
	for lit, fn := range c.literals {
		fn.observeFormation = !direct[lit] && len(fn.free) != 0 && c.readOnlyConstructor(lit.Body)
	}
	for fn, block := range syntax {
		sig := fn.sig
		c.indexSignature(sig, 0)
		if recv := sig.Recv(); recv != nil {
			params := []*types.Var{recv}
			for p := range sig.Params().Variables() {
				params = append(params, p)
			}
			expr := types.NewSignatureType(nil, nil, nil, types.NewTuple(params...), sig.Results(), sig.Variadic())
			c.indexSignature(expr, 1)
		}
		b := recording{census: c, fn: fn, labels: map[string]*labelTarget{}}
		ast.Inspect(block, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.LabeledStmt:
				if name := e.Label.Name; name != "_" {
					b.labels[name] = &labelTarget{entry: step{pos: e.Pos()}}
				}
			case *ast.BranchStmt:
				if e.Tok == token.GOTO {
					b.jump = e.Pos()
				}
			}
			return true
		})
		done := &step{run: func(w *workItem, s *flow) { w.complete(s) }}
		fn.entry = b.block(block.List, done, exits{})
	}
	init := &body{id: c.id()}
	b := recording{census: c, fn: init}
	init.entry = b.segment(token.NoPos, nil, func() {
		// Zero initialization precedes the type checker's dependency order.
		for _, files := range c.files {
			for _, file := range files {
				for _, decl := range file.Decls {
					if d, ok := decl.(*ast.GenDecl); ok && d.Tok == token.VAR {
						for _, spec := range d.Specs {
							v := spec.(*ast.ValueSpec)
							if len(v.Values) == 0 {
								b.declaration(v)
							}
						}
					}
				}
			}
		}
		for _, entry := range c.initializers {
			g := b.beginOperands()
			rhs := b.expr(entry.Rhs)
			ds := make([]assignmentTarget, len(entry.Lhs))
			for i, obj := range entry.Lhs {
				if tracked(obj.Type()) && obj.Name() != "_" {
					n := c.shared(c.globals, obj)
					ds[i] = assignmentTarget{tracked: true, pos: obj.Pos(), field: n, site: b.escapeSite(n)}
				}
			}
			b.endOperands(g)
			b.writes(ds, []int{rhs}, nil, false)
			b.discard(g)
		}
	})
	c.apply(init, newFlow(), true)
	for _, fn := range c.funcs {
		c.apply(fn, newFlow(), true)
	}
}

// A captured reader that only constructs a result contributes its entry
// vocabulary as before. This observation does not invoke a writer, export a
// callable, or change the cell that a later real invocation will read.
func (c *census) readOnlyConstructor(block *ast.BlockStmt) bool {
	if len(block.List) != 1 {
		return false
	}
	ret, ok := block.List[0].(*ast.ReturnStmt)
	if !ok {
		return false
	}
	constructor, readOnly := false, true
	ast.Inspect(ret, func(n ast.Node) bool {
		if !readOnly {
			return false
		}
		switch e := n.(type) {
		case *ast.FuncLit:
			readOnly = false
		case *ast.CallExpr:
			readOnly = c.info.Types[e.Fun].IsType() || c.info.Types[e].Value != nil
		case *ast.UnaryExpr:
			readOnly = e.Op != token.ARROW && !(e.Op == token.AND && isString(c.info.TypeOf(e.X)))
		case *ast.CompositeLit:
			if st, ok := c.info.TypeOf(e).Underlying().(*types.Struct); ok {
				for i := 0; i < st.NumFields(); i++ {
					t := st.Field(i).Type()
					if isFunction(t) {
						readOnly = false
						break
					}
					constructor = constructor || isString(t)
				}
			}
		}
		return readOnly
	})
	return readOnly && constructor
}

// A segment records an ordered sequence; statement continuations are built
// backwards so branching, select exits and loop back edges share successors.
func (b *recording) segment(pos token.Pos, next *step, build func()) *step {
	original := b.tail
	entry := &step{pos: pos}
	b.tail = entry
	build()
	if next != nil {
		b.tail.next = append(b.tail.next, next)
	}
	b.tail = original
	return entry
}

func (b *recording) append(s *step) {
	b.tail.next = append(b.tail.next, s)
	b.tail = s
}

func (b *recording) emit(run func(*workItem, *flow)) {
	b.append(&step{transfer: run})
}

func (b *recording) discard(g *operands) {
	b.emit(func(_ *workItem, s *flow) { s.forget(g.temps) })
}

func (b *recording) evaluate(xs ...ast.Expr) {
	g := b.beginOperands()
	b.expressions(xs)
	b.endOperands(g)
	b.discard(g)
}

func (b *recording) declaration(v *ast.ValueSpec) {
	g := b.beginOperands()
	ds := make([]assignmentTarget, len(v.Names))
	defaults := make([]datum, len(v.Names))
	for i, name := range v.Names {
		// Declared names are not expressions in types.Info.
		obj := b.object(name)
		if obj != nil && name.Name != "_" && tracked(obj.Type()) {
			d := assignmentTarget{tracked: true, pos: name.Pos(), object: obj, boxed: b.captured[obj], fresh: true}
			if isGlobalVariable(obj) {
				d.field = b.shared(b.globals, obj)
				d.site = b.escapeSite(d.field)
				d.object = nil
			}
			ds[i] = d
			defaults[i] = b.zero(obj.Type(), name.Pos())
		}
	}
	xs := b.expressions(v.Values)
	b.endOperands(g)
	b.writes(ds, xs, defaults, false)
	b.discard(g)
}

func (b *recording) assignment(lhs, rhs []ast.Expr, compound bool, receive token.Pos) {
	g := b.beginOperands()
	ds := b.destinations(lhs)
	xs := b.expressions(rhs)
	b.endOperands(g)
	var defaults []datum
	if receive.IsValid() {
		defaults = []datum{b.unknown(receive)}
	}
	b.writes(ds, xs, defaults, compound)
	b.discard(g)
}

func (b *recording) block(stmts []ast.Stmt, next *step, targets exits) *step {
	for i := len(stmts) - 1; i >= 0; i-- {
		next = b.stmt(stmts[i], next, targets, nil)
	}
	return next
}

func (b *recording) stmt(stmt ast.Stmt, next *step, targets exits, label *labelTarget) *step {
	switch s := stmt.(type) {
	case nil:
		return next
	case *ast.BlockStmt:
		return b.block(s.List, next, targets)
	case *ast.IfStmt:
		yes, no := b.stmt(s.Body, next, targets, nil), b.stmt(s.Else, next, targets, nil)
		dispatch := &step{next: []*step{yes, no}}
		cond := b.segment(s.Pos(), dispatch, func() { b.evaluate(s.Cond) })
		return b.stmt(s.Init, cond, targets, nil)
	case *ast.BranchStmt:
		switch s.Tok {
		case token.BREAK:
			target := targets.stop
			if s.Label != nil {
				target = b.labels[s.Label.Name].stop
			}
			return &step{pos: s.Pos(), next: []*step{target}}
		case token.CONTINUE:
			target := targets.advance
			if s.Label != nil {
				target = b.labels[s.Label.Name].advance
			}
			return &step{pos: s.Pos(), next: []*step{target}}
		case token.FALLTHROUGH:
			return &step{pos: s.Pos(), next: []*step{targets.fall}}
		case token.GOTO:
			target := &b.labels[s.Label.Name].entry
			pos := b.jump
			return &step{pos: s.Pos(), run: func(w *workItem, f *flow) {
				w.reach(w.app, next, f.fork())
				unknown := w.unknown(pos)
				for obj := range f.locals {
					f.locals[obj] = unknown
				}
				for _, id := range f.bindings {
					v := f.cells[id]
					v.value = unknown
					f.cells[id] = v
				}
				w.reach(w.app, target, f)
			}}
		}
	case *ast.LabeledStmt:
		if s.Label.Name == "_" {
			return b.stmt(s.Stmt, next, targets, nil)
		}
		label := b.labels[s.Label.Name]
		label.stop = next
		label.entry.next = []*step{b.stmt(s.Stmt, next, targets, label)}
		return &label.entry
	case *ast.ForStmt:
		head := &step{pos: s.For}
		post := b.stmt(s.Post, head, targets, nil)
		iteration := b.segment(token.NoPos, post, func() {
			if init, ok := s.Init.(*ast.AssignStmt); ok && init.Tok == token.DEFINE {
				for _, lhs := range init.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						obj := b.info.Defs[id]
						if b.captured[obj] {
							b.emit(func(_ *workItem, s *flow) { old := s.cells[s.bindings[obj]]; s.bind(obj, old.value, true, true) })
						}
					}
				}
			}
		})
		if label != nil {
			label.advance = iteration
		}
		loop := b.stmt(s.Body, iteration, exits{stop: next, advance: iteration}, nil)
		dispatch := &step{next: []*step{loop}}
		if s.Cond != nil {
			dispatch.next = append(dispatch.next, next)
		}
		head.next = []*step{b.segment(token.NoPos, dispatch, func() { b.evaluate(s.Cond) })}
		return b.stmt(s.Init, head, targets, nil)
	case *ast.RangeStmt:
		head := &step{pos: s.For}
		if label != nil {
			label.advance = head
		}
		loop := b.stmt(s.Body, head, exits{stop: next, advance: head}, nil)
		iteration := b.segment(token.NoPos, loop, func() {
			var lhs []ast.Expr
			if s.Key != nil {
				lhs = append(lhs, s.Key)
			}
			if s.Value != nil {
				lhs = append(lhs, s.Value)
			}
			if len(lhs) > 0 {
				b.assignment(lhs, nil, false, token.NoPos)
			}
		})
		head.next = []*step{next, iteration}
		return b.segment(s.Pos(), head, func() {
			if b.rangeEvaluated(s) {
				b.evaluate(s.X)
			}
		})
	case *ast.SelectStmt:
		dispatch := &step{}
		for _, item := range s.Body.List {
			cl := item.(*ast.CommClause)
			branch := b.block(cl.Body, next, exits{stop: next, advance: targets.advance})
			if recv, ok := cl.Comm.(*ast.AssignStmt); ok {
				branch = b.segment(cl.Pos(), branch, func() {
					b.assignment(recv.Lhs, nil, false, recv.Rhs[0].Pos())
				})
			}
			dispatch.next = append(dispatch.next, branch)
		}
		return b.segment(s.Pos(), dispatch, func() {
			// Common ordered sweep. A selected receive destination runs on its own
			// branch above; it cannot replay this channel operand.
			for _, item := range s.Body.List {
				switch comm := item.(*ast.CommClause).Comm.(type) {
				case *ast.SendStmt:
					b.evaluate(comm.Chan)
					b.evaluate(comm.Value)
				case *ast.ExprStmt:
					b.evaluate(ast.Unparen(comm.X).(*ast.UnaryExpr).X)
				case *ast.AssignStmt:
					b.evaluate(ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr).X)
				}
			}
		})
	case *ast.SwitchStmt:
		branch := b.switchCases(s.Body.List, next, targets, false)
		tag := b.segment(s.Pos(), branch, func() { b.evaluate(s.Tag) })
		return b.stmt(s.Init, tag, targets, nil)
	case *ast.TypeSwitchStmt:
		branch := b.switchCases(s.Body.List, next, targets, true)
		return b.stmt(s.Init, b.stmt(s.Assign, branch, targets, nil), targets, nil)
	case *ast.ReturnStmt:
		return b.segment(s.Pos(), nil, func() {
			g := b.beginOperands()
			xs := b.expressions(s.Results)
			b.endOperands(g)
			sig := b.fn.sig
			b.append(&step{run: func(w *workItem, f *flow) {
				f.results = make([]datum, sig.Results().Len())
				for i := range f.results {
					if !isFunction(sig.Results().At(i).Type()) {
						continue
					}
					switch {
					case len(xs) == 0:
						f.results[i], _ = f.read(sig.Results().At(i))
					case len(xs) == 1 && len(f.temps[xs[0]].slots) == len(f.results):
						f.results[i] = f.temps[xs[0]].slots[i]
					case i < len(xs):
						f.results[i] = f.temps[xs[i]]
					}
				}
				w.complete(f)
			}})
		})
	default:
		return b.segment(stmt.Pos(), next, func() {
			switch s := stmt.(type) {
			case *ast.DeclStmt:
				if d, ok := s.Decl.(*ast.GenDecl); ok && d.Tok == token.VAR {
					for _, spec := range d.Specs {
						b.declaration(spec.(*ast.ValueSpec))
					}
				}
			case *ast.AssignStmt:
				b.assignment(s.Lhs, s.Rhs, s.Tok != token.ASSIGN && s.Tok != token.DEFINE, token.NoPos)
			case *ast.IncDecStmt:
				b.assignment([]ast.Expr{s.X}, nil, true, token.NoPos)
			case *ast.ExprStmt:
				b.evaluate(s.X)
			case *ast.SendStmt:
				b.evaluate(s.Chan, s.Value)
			case *ast.GoStmt:
				b.detached(s.Call)
			case *ast.DeferStmt:
				b.detached(s.Call)
			}
		})
	}
	return next
}

func (b *recording) detached(call *ast.CallExpr) {
	g := b.beginOperands()
	b.call(call, false)
	b.endOperands(g)
	b.discard(g)
}

func (b *recording) switchCases(clauses []ast.Stmt, next *step, targets exits, typeSwitch bool) *step {
	dispatch := &step{}
	hasDefault := false
	fall := next
	for i := len(clauses) - 1; i >= 0; i-- {
		cl := clauses[i].(*ast.CaseClause)
		hasDefault = hasDefault || len(cl.List) == 0
		branch := b.block(cl.Body, next, exits{stop: next, advance: targets.advance, fall: fall})
		fall = branch
		if !typeSwitch {
			branch = b.segment(cl.Pos(), branch, func() { b.evaluate(cl.List...) })
		}
		dispatch.next = append(dispatch.next, branch)
	}
	if !hasDefault {
		dispatch.next = append(dispatch.next, next)
	}
	return dispatch
}

func (b *recording) rangeEvaluated(s *ast.RangeStmt) bool {
	if s.Value != nil {
		if id, ok := s.Value.(*ast.Ident); !ok || id.Name != "_" {
			return true
		}
	}
	tv := b.info.Types[s.X]
	if tv.Value != nil {
		return false
	}
	t := tv.Type.Underlying()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem().Underlying()
	}
	if _, array := t.(*types.Array); !array {
		return true
	}
	evaluated := false
	ast.Inspect(s.X, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if !b.info.Types[e.Fun].IsType() {
				if b.info.Types[e].Value != nil {
					return false
				}
				evaluated = true
			}
		case *ast.UnaryExpr:
			evaluated = evaluated || e.Op == token.ARROW
		}
		return !evaluated
	})
	return evaluated
}
