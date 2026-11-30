package codecensus

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"sort"
)

// Target identifies a field by its declaring type, not a local/import name.
// Registered is the allowed vocabulary at this output boundary. AllowEmpty is
// for boundaries that normalize an empty code before rendering it.
type Target struct {
	Package, Type, Field, Namespace string
	Registered                      []string
	AllowEmpty                      bool
}

// Diagnostic locates an unregistered literal or an unproven source expression.
type Diagnostic struct {
	Position           token.Position
	Namespace, Message string
}

func (d Diagnostic) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", d.Position.Filename, d.Position.Line, d.Namespace, d.Message)
}

// Result contains sorted code sets and deterministic, deduplicated diagnostics.
type Result struct {
	Codes       map[string][]string
	Diagnostics []Diagnostic
}

type value struct {
	text    string
	pos     token.Pos
	unknown bool
}

// A method expression and a bound method value share a declaration, but only
// the expression takes an explicit receiver argument. Keep that distinction
// with the callable through variables, conversions and returned result slots.
type callable struct {
	signature        *types.Signature
	explicitReceiver bool
}
type node struct {
	functions []callable
	values    []value
	edges     []*node
	// slots holds declared result positions for a multi-result expression.
	// A scalar callable is the one-position case and does not use slots.
	slots []*node
}
type environment map[types.Object]*node

// Capture membership follows control flow, separately from lexical values.
// Only concrete captures (a reader or an escape) make a local write weak.
type capture struct {
	parents []*capture
	reader  *node
	escaped bool
	delayed delayedWrite
	// A delayed body can invoke enclosing writers, but traversing the body
	// must not publish its writes to enclosing readers at formation.
	enclosing *capture
}

type delayedWrite struct {
	function *types.Signature
	value    *node
}

type scope struct {
	values   environment
	captures map[types.Object]*capture
}

type invocation struct {
	function     *node
	args         []*node
	argPositions []token.Pos
	results      []*node
	funType      types.Type
	pos          token.Pos
	effects      []callEffect
}

type census struct {
	operands      *operands
	calls         []invocation
	localWrites   []localWrite
	free          map[*ast.FuncLit]map[types.Object]bool
	capturable    map[types.Object]bool
	loopContinues []*[]*scope
	breakExits    []*[]*scope
	returnExits   *[]*scope
	jump          token.Pos
	*sourceImporter
	fields  map[types.Object]*node
	params  map[types.Object]*node
	results map[*types.Signature][]*node
	bodies  map[*types.Signature]bool
	current *types.Signature
	funcs   map[*types.Func]bool
	globals environment
}

// Analyze checks supplied source bodies. Constants, lexical local assignments,
// branch joins, direct helper arguments and typed field forwarding are followed.
// Other string-producing expressions fail closed when they reach a target.
// Field vocabularies and helper parameters are joined across the supplied
// program; this is a closed-source census, not a proof about external embedders.
func Analyze(sources []Source, fallback types.Importer, targets []Target) (Result, error) {
	parsed, err := parse(sources, fallback)
	if err != nil {
		return Result{}, err
	}
	c := &census{sourceImporter: parsed, fields: map[types.Object]*node{}, params: map[types.Object]*node{}, results: map[*types.Signature][]*node{}, bodies: map[*types.Signature]bool{}, funcs: map[*types.Func]bool{}, globals: environment{}}
	globals := &scope{values: c.globals, captures: map[types.Object]*capture{}}
	c.indexCaptures()
	for _, files := range c.files {
		for _, file := range files {
			for _, decl := range file.Decls {
				if f, ok := decl.(*ast.FuncDecl); ok {
					fn := c.info.Defs[f.Name].(*types.Func)
					c.funcs[fn] = true
					sig := fn.Type().(*types.Signature)
					for i := 0; i < sig.Params().Len(); i++ {
						p := sig.Params().At(i)
						c.params[p] = &node{}
					}
				}
			}
		}
	}
	// Zero-initialized globals exist before explicit initializers. Replay those
	// initializers in Go dependency order, including supplied imported packages.
	// Later writes still join the shared global cell.
	for _, files := range c.files {
		for _, file := range files {
			for _, decl := range file.Decls {
				if d, ok := decl.(*ast.GenDecl); ok && d.Tok == token.VAR {
					for _, spec := range d.Specs {
						if len(spec.(*ast.ValueSpec).Values) == 0 {
							c.declaration(&ast.GenDecl{Tok: token.VAR, Specs: []ast.Spec{spec}}, globals)
						}
					}
				}
			}
		}
	}
	for _, init := range c.initializers {
		finish := c.beginOperands()
		values := unpackResults([]*node{c.expr(init.Rhs, globals)}, len(init.Lhs))
		finish()
		for i, obj := range init.Lhs {
			v := unknown(init.Rhs.Pos())
			if i < len(values) {
				v = values[i]
			}
			c.writeAssignment(assignmentTarget{pos: obj.Pos(), object: obj, tracked: isString(obj.Type()) || isFunction(obj.Type())}, v, globals, false)
		}
	}
	for _, files := range c.files {
		for _, file := range files {
			for _, decl := range file.Decls {
				if f, ok := decl.(*ast.FuncDecl); ok && f.Body != nil {
					c.functionBody(f.Body, c.info.Defs[f.Name].Type().(*types.Signature), globals.fork(), nil)
				}
			}
		}
	}
	// Connect calls after all bodies are read: a callback may be passed through
	// several helpers or around a loop before its closure is invoked.
	effects := c.linkCaptures()
	connected := map[int]map[callable]bool{}
	for changed := true; changed; {
		changed = false
		for i, call := range c.calls {
			if connected[i] == nil {
				connected[i] = map[callable]bool{}
			}
			for _, fn := range functionValues(call.function, map[*node]bool{}) {
				if connected[i][fn] {
					continue
				}
				connected[i][fn] = true
				changed = true
				sig := fn.signature
				for _, edge := range effects[i][sig] {
					edge.destination.edges = append(edge.destination.edges, edge.source)
				}
				args := call.args
				if fn.explicitReceiver && len(args) > 0 {
					args = args[1:]
				}
				for j, arg := range args {
					if j < sig.Params().Len() {
						p := sig.Params().At(j)
						if n := c.params[p]; n != nil {
							n.edges = append(n.edges, arg)
						}
					}
				}
				dests := c.results[sig]
				for pos, slot := range call.results {
					if slot == nil || pos >= len(dests) || dests[pos] == nil {
						continue
					}
					slot.edges = append(slot.edges, dests[pos])
				}
			}
		}
	}
	// Unknown alternatives are independent of the known-callee fixed point.
	// Propagate them through returned callable slots before deciding that any
	// downstream invocation is fully resolved. A known alternative cannot erase
	// an unresolved alternative in the same position.
	unresolved := map[int]bool{}
	for changed := true; changed; {
		changed = false
		for i, call := range c.calls {
			if unresolved[i] || len(connected[i]) != 0 && !c.hasUnknown(call.function) {
				continue
			}
			unresolved[i] = true
			changed = true
			for _, slot := range call.results {
				if slot != nil {
					slot.edges = append(slot.edges, unknown(call.pos))
				}
			}
			c.unresolvedCall(call)
		}
	}
	for obj, n := range c.params {
		if len(n.edges) == 0 {
			n.values = append(n.values, value{pos: obj.Pos(), unknown: true})
		}
	}
	for obj, n := range c.fields {
		if len(n.edges) == 0 {
			n.values = append(n.values, value{pos: obj.Pos(), unknown: true})
		}
	}
	result := Result{Codes: map[string][]string{}}
	seen := map[string]bool{}
	for _, target := range targets {
		p := c.packages[target.Package]
		if p == nil {
			return result, fmt.Errorf("census target package %s is absent", target.Package)
		}
		obj := p.Scope().Lookup(target.Type)
		if obj == nil {
			return result, fmt.Errorf("census target type %s.%s is absent", target.Package, target.Type)
		}
		field, _, _ := types.LookupFieldOrMethod(obj.Type(), true, p, target.Field)
		if field == nil {
			return result, fmt.Errorf("census target field %s.%s.%s is absent", target.Package, target.Type, target.Field)
		}
		root := c.fields[field]
		if root == nil {
			return result, fmt.Errorf("census target %s.%s.%s has no source writes", target.Package, target.Type, target.Field)
		}
		registered := map[string]bool{}
		for _, code := range target.Registered {
			registered[code] = true
		}
		codes := map[string]bool{}
		values := c.resolve(root, map[*node]bool{})
		if len(values) == 0 {
			values = []value{{pos: field.Pos(), unknown: true}}
		}
		for _, v := range values {
			if !v.unknown && v.text == "" && target.AllowEmpty {
				continue
			}
			message := ""
			if v.unknown {
				message = "cannot prove code expression; use a constant or a supported assignment flow"
			} else {
				codes[v.text] = true
				if !registered[v.text] {
					message = fmt.Sprintf("unregistered code %q", v.text)
				}
			}
			if message != "" {
				d := Diagnostic{c.fset.Position(v.pos), target.Namespace, message}
				key := d.String()
				if !seen[key] {
					seen[key] = true
					result.Diagnostics = append(result.Diagnostics, d)
				}
			}
		}
		for code := range codes {
			result.Codes[target.Namespace] = append(result.Codes[target.Namespace], code)
		}
		sort.Strings(result.Codes[target.Namespace])
	}
	sort.Slice(result.Diagnostics, func(i, j int) bool {
		a, b := result.Diagnostics[i], result.Diagnostics[j]
		if a.Position.Filename != b.Position.Filename {
			return a.Position.Filename < b.Position.Filename
		}
		if a.Position.Line != b.Position.Line {
			return a.Position.Line < b.Position.Line
		}
		return a.String() < b.String()
	})
	return result, nil
}
func (c *census) resolve(n *node, seen map[*node]bool) []value {
	if n == nil || seen[n] {
		return nil
	}
	seen[n] = true
	result := append([]value(nil), n.values...)
	for _, edge := range n.edges {
		result = append(result, c.resolve(edge, seen)...)
	}
	return result
}
func unknown(pos token.Pos) *node              { return &node{values: []value{{pos: pos, unknown: true}}} }
func literal(text string, pos token.Pos) *node { return &node{values: []value{{text: text, pos: pos}}} }
func join(nodes ...*node) *node                { return &node{edges: nodes} }
func (env *scope) fork() *scope {
	return &scope{values: maps.Clone(env.values), captures: maps.Clone(env.captures)}
}

// Keep only bindings already in scope and use only the supplied continuations.
func (env *scope) joinPaths(paths ...*scope) bool {
	if len(paths) == 0 {
		return false
	}
	for obj := range env.values {
		v := paths[0].values[obj]
		live := paths[0].captures[obj]
		for _, path := range paths[1:] {
			if next := path.values[obj]; next != v {
				v = join(v, next)
			}
			live = joinCaptures(live, path.captures[obj])
		}
		env.values[obj] = v
		if live != nil {
			env.captures[obj] = live
		} else {
			delete(env.captures, obj)
		}
	}
	return true
}

func joinCaptures(a, b *capture) *capture {
	if a == nil || a == b {
		return b
	}
	if b == nil {
		return a
	}
	return &capture{parents: []*capture{a, b}}
}

// Identify which locals may need an initially empty capture header at a loop.
// A used local whose declaration precedes a literal is free in that literal.
func (c *census) indexCaptures() {
	c.free = map[*ast.FuncLit]map[types.Object]bool{}
	c.capturable = map[types.Object]bool{}
	for _, files := range c.files {
		for _, file := range files {
			ast.Inspect(file, func(n ast.Node) bool {
				switch e := n.(type) {
				case *ast.FuncLit:
					free := map[types.Object]bool{}
					ast.Inspect(e.Body, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok {
							if obj, ok := c.info.Uses[id].(*types.Var); ok && !obj.IsField() && obj.Pos() < e.Pos() &&
								!isGlobalVariable(obj) && (isString(obj.Type()) || isFunction(obj.Type())) {
								free[obj] = true
								c.capturable[obj] = true
							}
						}
						return true
					})
					c.free[e] = free
				case *ast.UnaryExpr:
					if id, ok := ast.Unparen(e.X).(*ast.Ident); ok && e.Op == token.AND {
						if obj, ok := c.info.Uses[id].(*types.Var); ok && isString(obj.Type()) && !isGlobalVariable(obj) {
							c.capturable[obj] = true
						}
					}
				}
				return true
			})
		}
	}
}
func (c *census) field(obj types.Object) *node {
	if c.fields[obj] == nil {
		c.fields[obj] = &node{}
	}
	return c.fields[obj]
}
func (c *census) object(id *ast.Ident) types.Object {
	if o := c.info.Defs[id]; o != nil {
		return o
	}
	return c.info.Uses[id]
}
func isString(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}

func (c *census) expr(e ast.Expr, env *scope) *node {
	if e == nil {
		return nil
	}
	if tv := c.info.Types[e]; tv.Value != nil && tv.Value.Kind() == constant.String {
		return literal(constant.StringVal(tv.Value), e.Pos())
	}
	switch e := e.(type) {
	case *ast.Ident:
		obj := c.object(e)
		if n := env.values[obj]; n != nil {
			return c.readOperand(obj, n)
		}
		if p := c.params[obj]; p != nil {
			return c.readOperand(obj, p)
		}
		if fn, ok := obj.(*types.Func); ok && c.funcs[fn] {
			return &node{functions: []callable{{signature: fn.Type().(*types.Signature)}}}
		}
		return unknown(e.Pos())
	case *ast.ParenExpr:
		return c.expr(e.X, env)
	case *ast.SelectorExpr:
		c.expr(e.X, env)
		if sel := c.info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal {
			return c.field(sel.Obj())
		}
		if fn, ok := c.info.Uses[e.Sel].(*types.Func); ok && c.funcs[fn] {
			sel := c.info.Selections[e]
			return &node{functions: []callable{{signature: fn.Type().(*types.Signature), explicitReceiver: sel != nil && sel.Kind() == types.MethodExpr}}}
		}
		return unknown(e.Pos())
	case *ast.CallExpr:
		return c.call(e, env, true)
	case *ast.CompositeLit:
		st, ok := c.info.TypeOf(e).Underlying().(*types.Struct)
		written := map[*types.Var]bool{}
		for i, element := range e.Elts {
			rhs := element
			var field *types.Var
			if kv, keyed := element.(*ast.KeyValueExpr); keyed {
				rhs = kv.Value
				if ok { // Struct keys name fields; map/array keys are expressions.
					if id, ok := kv.Key.(*ast.Ident); ok {
						field, _ = c.info.Uses[id].(*types.Var)
					}
				} else {
					c.expr(kv.Key, env)
				}
			} else if ok && i < st.NumFields() {
				field = st.Field(i)
			}
			v := c.expr(rhs, env)
			written[field] = true
			if field != nil && (isString(field.Type()) || isFunction(field.Type())) {
				c.field(field).edges = append(c.field(field).edges, v)
			}
		}
		if ok {
			for i := 0; i < st.NumFields(); i++ {
				field := st.Field(i)
				if !written[field] && isString(field.Type()) {
					c.field(field).edges = append(c.field(field).edges, literal("", e.Pos()))
				}
			}
		}
		return unknown(e.Pos())
	case *ast.UnaryExpr:
		if e.Op == token.AND && isString(c.info.TypeOf(e.X)) {
			// Taking a string address permits unmodeled mutation. Evaluate the
			// destination once, then attach uncertainty to that destination.
			target := c.assignmentTarget(e.X, env)
			if obj := target.object; obj != nil && !isGlobalVariable(obj) {
				// Escape uncertainty outlives ordinary replacement on this path.
				// Keep subsequent writes weak without interpreting aliases.
				env.captures[obj] = &capture{parents: []*capture{env.captures[obj]}, escaped: true}
			}
			c.writeAssignment(target, unknown(e.Pos()), env, false)
			return target.read
		}
		return c.expr(e.X, env)
	case *ast.BinaryExpr:
		c.expr(e.X, env)
		c.expr(e.Y, env)
	case *ast.IndexExpr:
		c.expr(e.X, env)
		c.expr(e.Index, env)
	case *ast.SliceExpr:
		c.expr(e.X, env)
		c.expr(e.Low, env)
		c.expr(e.High, env)
		c.expr(e.Max, env)
	case *ast.StarExpr:
		return c.expr(e.X, env)
	case *ast.TypeAssertExpr:
		c.expr(e.X, env)
	case *ast.FuncLit:
		return c.funcLiteral(e, env, false)
	case *ast.KeyValueExpr:
		c.expr(e.Key, env)
		c.expr(e.Value, env)
	}
	return unknown(e.Pos())
}

func (c *census) call(e *ast.CallExpr, env *scope, immediate bool) *node {
	if c.info.Types[e.Fun].IsType() && len(e.Args) == 1 {
		// A conversion is an expression, not an invocation boundary.
		arg := c.expr(e.Args[0], env)
		dst, src := c.info.TypeOf(e), c.info.TypeOf(e.Args[0])
		if (isString(dst) && isString(src)) || (isFunction(dst) && isFunction(src)) {
			return arg
		}
		// Legal aggregate conversions connect type fields, even when the
		// converted value is subsequently forwarded through another helper.
		c.convertFields(dst, src, false, map[[2]types.Type]bool{})
		return unknown(e.Pos())
	}
	finish := c.beginOperands()
	// Evaluate calls inside the function operand before argument calls.
	// Ordinary reads retain possible capture effects through this phase.
	var fun *node
	callee := ast.Unparen(e.Fun)
	if immediate {
		// A function-to-function conversion does not execute or defer its
		// operand. A literal under it is still invoked by this call.
		for {
			conv, ok := callee.(*ast.CallExpr)
			if !ok || len(conv.Args) != 1 || !c.info.Types[conv.Fun].IsType() ||
				!isFunction(c.info.TypeOf(conv)) || !isFunction(c.info.TypeOf(conv.Args[0])) {
				break
			}
			callee = ast.Unparen(conv.Args[0])
		}
	}
	lit, direct := callee.(*ast.FuncLit)
	direct = immediate && direct
	if !direct {
		fun = c.expr(e.Fun, env)
	}
	args := make([]*node, len(e.Args))
	for i, arg := range e.Args {
		args[i] = c.expr(arg, env)
	}
	finish()
	if direct {
		fun = c.funcLiteral(lit, env, true)
	}
	if len(e.Args) == 1 && e.Ellipsis == token.NoPos && args[0] != nil && len(args[0].slots) > 1 {
		args = args[0].slots
	}
	pos := e.Pos()
	for _, arg := range e.Args {
		if isString(c.info.TypeOf(arg)) {
			pos = arg.Pos()
			break
		}
	}
	argPositions := make([]token.Pos, len(args))
	for i := range argPositions {
		argPositions[i] = pos
		if len(args) == len(e.Args) {
			argPositions[i] = e.Args[i].Pos()
		}
	}
	call := invocation{function: fun, args: args, argPositions: argPositions, funType: c.info.TypeOf(e.Fun), pos: pos}
	if !direct {
		for obj, live := range env.captures {
			delta := &node{}
			call.effects = append(call.effects, callEffect{live, delta})
			if immediate {
				// Reserve a post-call version now. The callee and captured
				// binding may only become reachable once back edges are linked.
				env.values[obj] = join(env.values[obj], delta)
				if c.operands != nil {
					c.operands.effects[obj] = append(c.operands.effects[obj], delta)
				}
			}
		}
	}
	result, slots := callResults(e.Pos(), c.info.TypeOf(e))
	call.results = slots
	c.calls = append(c.calls, call)
	return result
}

func (c *census) funcLiteral(e *ast.FuncLit, env *scope, immediate bool) *node {
	sig := c.info.TypeOf(e).(*types.Signature)
	body := env.fork()
	if !immediate {
		// A delayed body reads shared storage. Only its free variables hold
		// live dependencies; lexical reads in the enclosing scope do not.
		for obj := range c.free[e] {
			if current := env.values[obj]; current != nil {
				reader := join(current)
				writes := &node{}
				live := &capture{parents: []*capture{env.captures[obj]}, reader: reader, delayed: delayedWrite{sig, writes}}
				env.captures[obj] = live
				body.captures[obj] = &capture{reader: writes, enclosing: live}
				body.values[obj] = reader
			}
		}
	}
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		if c.params[p] == nil {
			c.params[p] = &node{}
		}
	}
	outer := c.operands
	c.operands = nil
	var exits []*scope
	if immediate {
		c.functionBody(e.Body, sig, body, &exits)
	} else {
		c.functionBody(e.Body, sig, body, nil)
	}
	c.operands = outer
	if immediate && body.joinPaths(exits...) {
		for obj, before := range env.values {
			if !isGlobalVariable(obj) {
				if live, ok := body.captures[obj]; ok {
					env.captures[obj] = live
				}
				if after := body.values[obj]; after != before {
					// Preserve the conservative union for a write through a
					// closure, without making an earlier value live.
					c.setLocal(env, obj, join(before, after))
				}
			}
		}
	}
	return &node{functions: []callable{{signature: sig}}}
}

// convertFields follows corresponding fields of a type-checked conversion.
// Pointers and slices share storage, so writes through either type reach both
// vocabularies. Value conversions only forward from source to destination.
func (c *census) convertFields(dst, src types.Type, shared bool, seen map[[2]types.Type]bool) {
	pair := [2]types.Type{dst, src}
	if seen[pair] {
		return
	}
	seen[pair] = true
	switch d := dst.Underlying().(type) {
	case *types.Pointer:
		if s, ok := src.Underlying().(*types.Pointer); ok {
			c.convertFields(d.Elem(), s.Elem(), true, seen)
		} else if _, ok := src.Underlying().(*types.Slice); ok {
			// A slice-to-array-pointer conversion aliases the slice's elements.
			c.convertFields(d.Elem(), src, true, seen)
		}
	case *types.Slice:
		if s, ok := src.Underlying().(*types.Slice); ok {
			c.convertFields(d.Elem(), s.Elem(), true, seen)
		}
	case *types.Array:
		switch s := src.Underlying().(type) {
		case *types.Array:
			c.convertFields(d.Elem(), s.Elem(), shared, seen)
		case *types.Slice:
			c.convertFields(d.Elem(), s.Elem(), shared, seen)
		}
	case *types.Struct:
		if s, ok := src.Underlying().(*types.Struct); ok {
			for i := 0; i < d.NumFields(); i++ {
				df, sf := d.Field(i), s.Field(i)
				if isString(df.Type()) {
					dn, sn := c.field(df), c.field(sf)
					if dn != sn {
						dn.edges = append(dn.edges, sn)
						if shared {
							sn.edges = append(sn.edges, dn)
						}
					}
				} else {
					c.convertFields(df.Type(), sf.Type(), shared, seen)
				}
			}
		}
	}
}

func (c *census) declaration(d *ast.GenDecl, env *scope) {
	if d.Tok != token.VAR {
		return
	}
	for _, spec := range d.Specs {
		v := spec.(*ast.ValueSpec)
		finish := c.beginOperands()
		lhs := make([]ast.Expr, len(v.Names))
		for i, name := range v.Names {
			lhs[i] = name
		}
		targets := c.assignmentTargets(lhs, env)
		values := make([]*node, len(v.Values))
		for i, e := range v.Values {
			values[i] = c.expr(e, env)
		}
		finish()
		values = unpackResults(values, len(v.Names))
		for i, name := range v.Names {
			n := literal("", name.Pos())
			if i < len(values) {
				n = values[i]
			} else if len(values) > 0 {
				n = unknown(name.Pos())
			}
			c.writeAssignment(targets[i], n, env, false)
		}
	}
}

// block and stmt report whether control can reach the next statement.
func (c *census) block(b *ast.BlockStmt, env *scope) bool {
	if b != nil {
		for _, s := range b.List {
			// A jump can make a later label reachable past a lexical exit.
			if !c.stmt(s, env) && !c.jump.IsValid() {
				return false
			}
		}
	}
	return true
}
func (c *census) stmt(s ast.Stmt, env *scope) bool {
	switch s := s.(type) {
	case *ast.BlockStmt:
		return c.block(s, env)
	case *ast.DeclStmt:
		if d, ok := s.Decl.(*ast.GenDecl); ok {
			c.declaration(d, env)
		}
	case *ast.AssignStmt:
		// Resolve every destination and RHS before applying any write. A later
		// operand must not see a local replaced by an earlier assignment.
		finish := c.beginOperands()
		targets := c.assignmentTargets(s.Lhs, env)
		values := make([]*node, len(s.Rhs))
		for i, rhs := range s.Rhs {
			values[i] = c.expr(rhs, env)
		}
		finish()
		c.writeAssignments(targets, values, env, s.Tok != token.ASSIGN && s.Tok != token.DEFINE)
	case *ast.ExprStmt:
		c.statementOperands(env, s.X)
	case *ast.ReturnStmt:
		finish := c.beginOperands()
		returned := make([]*node, len(s.Results))
		for i, result := range s.Results {
			returned[i] = c.expr(result, env)
		}
		finish()
		c.keepReturnedCallables(s, returned, env)
		if c.returnExits != nil {
			*c.returnExits = append(*c.returnExits, env.fork())
		}
		return false
	case *ast.IfStmt:
		c.stmt(s.Init, env)
		c.statementOperands(env, s.Cond)
		yes, no := env.fork(), env.fork()
		var paths []*scope
		if c.block(s.Body, yes) {
			paths = append(paths, yes)
		}
		if c.stmt(s.Else, no) {
			paths = append(paths, no)
		}
		return env.joinPaths(paths...)
	case *ast.SwitchStmt:
		c.stmt(s.Init, env)
		c.statementOperands(env, s.Tag)
		var branches []*scope
		c.breakExits = append(c.breakExits, &branches)
		hasDefault := false
		var fall *scope
		for _, item := range s.Body.List {
			cl := item.(*ast.CaseClause)
			branch := env.fork()
			if fall != nil {
				branch.joinPaths(branch, fall)
			}
			fall = nil
			if len(cl.List) == 0 {
				hasDefault = true
			}
			c.statementOperands(branch, cl.List...)
			reachesEnd := c.block(&ast.BlockStmt{List: cl.Body}, branch)
			if len(cl.Body) > 0 {
				if last, ok := cl.Body[len(cl.Body)-1].(*ast.BranchStmt); ok && last.Tok == token.FALLTHROUGH {
					fall = branch
					continue
				}
			}
			if reachesEnd {
				branches = append(branches, branch)
			}
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		if !hasDefault {
			branches = append(branches, env)
		}
		return env.joinPaths(branches...)
	case *ast.BranchStmt:
		if s.Tok == token.BREAK && len(c.breakExits) > 0 {
			exits := c.breakExits[len(c.breakExits)-1]
			*exits = append(*exits, env.fork())
		}
		if s.Tok == token.CONTINUE && len(c.loopContinues) > 0 {
			continues := c.loopContinues[len(c.loopContinues)-1]
			*continues = append(*continues, env.fork())
		}
		return false
	case *ast.RangeStmt:
		c.statementOperands(env, s.X)
		branch, headers := c.loopEnv(env)
		var continues []*scope
		c.loopContinues = append(c.loopContinues, &continues)
		var exits []*scope
		c.breakExits = append(c.breakExits, &exits)
		var lhs []ast.Expr
		if s.Key != nil {
			lhs = append(lhs, s.Key)
		}
		if s.Value != nil {
			lhs = append(lhs, s.Value)
		}
		finish := c.beginOperands()
		targets := c.assignmentTargets(lhs, branch)
		finish()
		c.writeAssignments(targets, nil, branch, false)
		if c.block(s.Body, branch) {
			continues = append(continues, branch)
		}
		if branch.joinPaths(continues...) {
			closeLoop(branch, headers)
		}
		env.joinPaths(append(exits, headers)...)
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		c.loopContinues = c.loopContinues[:len(c.loopContinues)-1]
	case *ast.ForStmt:
		c.stmt(s.Init, env)
		branch, headers := c.loopEnv(env)
		c.statementOperands(branch, s.Cond)
		var continues []*scope
		c.loopContinues = append(c.loopContinues, &continues)
		var exits []*scope
		if s.Cond != nil {
			exits = append(exits, branch.fork())
		}
		c.breakExits = append(c.breakExits, &exits)
		if c.block(s.Body, branch) {
			continues = append(continues, branch)
		}
		// A continue executes this loop's post statement before its back edge.
		// Restore saved values even if the continuing path overwrote them.
		if branch.joinPaths(continues...) {
			// Variables declared by the init statement get a fresh binding
			// before post, initialized with the last iteration's value.
			if init, ok := s.Init.(*ast.AssignStmt); ok && init.Tok == token.DEFINE {
				for _, lhs := range init.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						delete(branch.captures, c.info.Defs[id])
					}
				}
			}
			c.stmt(s.Post, branch)
			closeLoop(branch, headers)
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		c.loopContinues = c.loopContinues[:len(c.loopContinues)-1]
		return env.joinPaths(exits...)
	case *ast.TypeSwitchStmt:
		var exits []*scope
		c.breakExits = append(c.breakExits, &exits)
		c.stmt(s.Init, env)
		c.stmt(s.Assign, env)
		hasDefault := false
		for _, item := range s.Body.List {
			cl := item.(*ast.CaseClause)
			hasDefault = hasDefault || len(cl.List) == 0
			branch := env.fork()
			if c.block(&ast.BlockStmt{List: cl.Body}, branch) {
				exits = append(exits, branch)
			}
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		if !hasDefault {
			exits = append(exits, env)
		}
		return env.joinPaths(exits...)
	case *ast.SelectStmt:
		// Every communication operand runs once, in source order, before any
		// case is selected. Receive destinations are not part of that phase.
		for _, item := range s.Body.List {
			switch comm := item.(*ast.CommClause).Comm.(type) {
			case *ast.SendStmt:
				c.statementOperands(env, comm.Chan)
				c.statementOperands(env, comm.Value)
			case *ast.ExprStmt:
				c.statementOperands(env, ast.Unparen(comm.X).(*ast.UnaryExpr).X)
			case *ast.AssignStmt:
				c.statementOperands(env, ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr).X)
			}
		}

		var exits []*scope
		c.breakExits = append(c.breakExits, &exits)
		for _, item := range s.Body.List {
			cl := item.(*ast.CommClause)
			branch := env.fork()
			if recv, ok := cl.Comm.(*ast.AssignStmt); ok {
				// Receive destinations run only in the selected case. Write
				// the unmodeled receive result without replaying its operand.
				finish := c.beginOperands()
				targets := c.assignmentTargets(recv.Lhs, branch)
				finish()
				c.writeAssignments(targets, []*node{unknown(recv.Rhs[0].Pos())}, branch, false)
			}
			if c.block(&ast.BlockStmt{List: cl.Body}, branch) {
				exits = append(exits, branch)
			}
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		return env.joinPaths(exits...)
	case *ast.GoStmt:
		c.call(s.Call, env, false)
	case *ast.DeferStmt:
		c.call(s.Call, env, false)
	case *ast.SendStmt:
		c.statementOperands(env, s.Chan, s.Value)
	case *ast.IncDecStmt:
		c.assign(s.X, unknown(s.Pos()), env, true)
	case *ast.LabeledStmt:
		return c.stmt(s.Stmt, env)
	}
	return true
}

func isFunction(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

func (c *census) hasUnknown(n *node) bool {
	for _, v := range c.resolve(n, map[*node]bool{}) {
		if v.unknown {
			return true
		}
	}
	return false
}

// unresolvedCall follows possible supplied callees' parameter dependencies,
// independent of whether they return a struct, interface, container or nothing.
// Signature compatibility bounds the candidates; it never establishes finite
// callable identity or connects unrelated result positions. Only parameters
// that can receive a string argument acquire uncertainty. Existing field edges
// carry that uncertainty to the namespaces those parameters actually affect.
func (c *census) unresolvedCall(call invocation) {
	if call.funType == nil {
		return
	}
	sig, ok := call.funType.Underlying().(*types.Signature)
	if !ok {
		return
	}
	for candidate := range c.bodies {
		offset := 0
		if !types.Identical(sig, candidate) {
			// An unresolved method expression has the receiver in its function
			// type, whereas the method declaration keeps Recv separate.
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
		for i := 0; i < candidate.Params().Len() && i+offset < len(call.args); i++ {
			p := candidate.Params().At(i)
			if isString(p.Type()) {
				pos := call.pos
				// An explicit receiver cannot be the location of a code argument,
				// even when the receiver itself has an underlying string type.
				if offset > 0 {
					pos = call.argPositions[i+offset]
				}
				c.params[p].edges = append(c.params[p].edges, unknown(pos))
			}
		}
	}
}

func functionValues(n *node, seen map[*node]bool) []callable {
	if n == nil || seen[n] {
		return nil
	}
	seen[n] = true
	result := append([]callable(nil), n.functions...)
	for _, edge := range n.edges {
		result = append(result, functionValues(edge, seen)...)
	}
	return result
}

func unpackResults(values []*node, count int) []*node {
	if count > 1 && len(values) == 1 && values[0] != nil && len(values[0].slots) == count {
		return values[0].slots
	}
	return values
}

func callResults(pos token.Pos, t types.Type) (*node, []*node) {
	if isFunction(t) {
		slot := &node{}
		return slot, []*node{slot}
	}
	tup, ok := t.(*types.Tuple)
	if !ok || tup.Len() == 0 {
		return unknown(pos), nil
	}
	slots := make([]*node, tup.Len())
	for i := 0; i < tup.Len(); i++ {
		if isFunction(tup.At(i).Type()) {
			slots[i] = &node{}
		} else {
			slots[i] = unknown(pos)
		}
	}
	return &node{slots: slots}, slots
}

func functionResults(sig *types.Signature) bool {
	if sig == nil {
		return false
	}
	for i := 0; i < sig.Results().Len(); i++ {
		if isFunction(sig.Results().At(i).Type()) {
			return true
		}
	}
	return false
}

func (c *census) keepReturnedCallables(ret *ast.ReturnStmt, values []*node, env *scope) {
	if c.current == nil {
		return
	}
	dests := c.results[c.current]
	if dests == nil {
		return
	}
	results := c.current.Results()
	if len(ret.Results) == 0 {
		for i := 0; i < results.Len(); i++ {
			if dests[i] == nil {
				continue
			}
			if value := env.values[results.At(i)]; value != nil {
				dests[i].edges = append(dests[i].edges, value)
			}
		}
		return
	}
	positioned := unpackResults(values, results.Len())
	if len(positioned) != results.Len() {
		return
	}
	for i, value := range positioned {
		if dests[i] == nil || value == nil {
			continue
		}
		dests[i].edges = append(dests[i].edges, value)
	}
}

func (c *census) functionBody(body *ast.BlockStmt, sig *types.Signature, env *scope, returns *[]*scope) {
	c.bodies[sig] = true
	previousJump, previousLoops, previousExits, previousFn := c.jump, c.loopContinues, c.breakExits, c.current
	previousReturns := c.returnExits
	defer func() {
		c.jump = previousJump
		c.loopContinues = previousLoops
		c.breakExits = previousExits
		c.current = previousFn
		c.returnExits = previousReturns
	}()
	c.jump = token.NoPos
	c.loopContinues = nil
	c.breakExits = nil
	c.current = sig
	c.returnExits = returns
	if functionResults(sig) && c.results[sig] == nil {
		dests := make([]*node, sig.Results().Len())
		for i := range dests {
			if isFunction(sig.Results().At(i).Type()) {
				dests[i] = &node{}
			}
		}
		c.results[sig] = dests
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if branch, ok := n.(*ast.BranchStmt); ok && (branch.Tok == token.GOTO || branch.Label != nil) {
			c.jump = branch.Pos()
		}
		return true
	})
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		env.values[p] = c.params[p]
	}
	if c.block(body, env) && returns != nil {
		*returns = append(*returns, env)
	}
}

// A loop header joins entry and back-edge values. Emissions inside the body
// therefore include later iterations, not just the first lexical traversal.
func (c *census) loopEnv(env *scope) (*scope, *scope) {
	headers := env.fork()
	for key, v := range env.values {
		headers.values[key] = join(v)
		if c.capturable[key] || env.captures[key] != nil {
			headers.captures[key] = &capture{parents: []*capture{env.captures[key]}}
		}
	}
	return headers.fork(), headers
}
func closeLoop(branch, headers *scope) {
	for key, header := range headers.values {
		if next := branch.values[key]; next != header {
			header.edges = append(header.edges, next)
		}
	}
	for key, header := range headers.captures {
		if next := branch.captures[key]; next != nil && next != header {
			header.parents = append(header.parents, next)
		}
	}
}
