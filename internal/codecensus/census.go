package codecensus

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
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
	text      string
	pos       token.Pos
	unknown   bool
	selection *types.Selection // Unknown method value or expression, with checked receiver evidence.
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
type environment struct {
	bindings map[types.Object]*node
	// Possible nearest recovering calls on the paths to this statement.
	recoveryExits []*paths
}

type paths []*environment

type invocation struct {
	function     *node
	args         []*node
	argPositions []token.Pos
	results      []*node // Callable slots only, at their physical result ordinals.
	signature    *types.Signature
	pos          token.Pos
	lparen       token.Pos // Distinguishes nested calls with the same start.
}

type census struct {
	namedLiterals  map[types.Object]*ast.FuncLit
	inlineLiterals map[*ast.FuncLit]bool
	operandEffects map[types.Object]*node
	returnExits    *paths
	calls          []invocation
	loopContinues  []*paths
	breakExits     []*paths
	jump           token.Pos
	*sourceImporter
	captures         map[types.Object]*node
	fields           map[types.Object]*node
	params           map[types.Object]*node
	results          map[*types.Signature][]*node
	callShapes       map[callable][]*types.Signature
	selectionEffects map[*types.Selection][]receiverEffect
	interfaceEffects []receiverEffect
	receiverCalls    map[token.Pos][]*types.Signature
	current          *types.Signature
	funcs            map[*types.Func]*ast.FuncDecl
	globals          *environment
}

// Analyze checks supplied source bodies. Constants, lexical and source-backed
// package assignments, branch joins, known helper arguments and typed field
// forwarding are followed.
// Other string-producing expressions fail closed when they reach a target.
// Field vocabularies and helper parameters are joined across the supplied
// program; this is a closed-source census, not a proof about external embedders.
func Analyze(sources []Source, fallback types.Importer, targets []Target) (Result, error) {
	parsed, err := parse(sources, fallback)
	if err != nil {
		return Result{}, err
	}
	c := &census{sourceImporter: parsed, namedLiterals: map[types.Object]*ast.FuncLit{}, inlineLiterals: map[*ast.FuncLit]bool{}, captures: map[types.Object]*node{}, fields: map[types.Object]*node{}, params: map[types.Object]*node{}, results: map[*types.Signature][]*node{}, callShapes: map[callable][]*types.Signature{}, funcs: map[*types.Func]*ast.FuncDecl{}, globals: &environment{bindings: map[types.Object]*node{}}}
	for _, files := range c.files {
		for _, file := range files {
			for _, decl := range file.Decls {
				if f, ok := decl.(*ast.FuncDecl); ok {
					fn := c.info.Defs[f.Name].(*types.Func)
					c.funcs[fn] = f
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
							c.declaration(&ast.GenDecl{Tok: token.VAR, Specs: []ast.Spec{spec}}, c.globals)
						}
					}
				}
			}
		}
	}
	for _, init := range c.initializers {
		finish := c.beginOperands()
		values := unpackResults([]*node{c.expr(init.Rhs, c.globals)}, len(init.Lhs))
		finish()
		for i, obj := range init.Lhs {
			v := unknown(init.Rhs.Pos())
			if i < len(values) {
				v = values[i]
			}
			c.writeAssignment(assignmentTarget{pos: obj.Pos(), object: obj, tracked: isString(obj.Type()) || isFunction(obj.Type())}, v, c.globals, false)
		}
	}
	for _, files := range c.files {
		for _, file := range files {
			for _, decl := range file.Decls {
				if f, ok := decl.(*ast.FuncDecl); ok && f.Body != nil {
					c.functionBody(f.Body, c.info.Defs[f.Name].Type().(*types.Signature), copyEnv(c.globals), nil)
				}
			}
		}
	}
	// Register effective value shapes under their source declaration, whose
	// parameters own the dependency nodes.
	for id, instance := range c.info.Instances {
		if fn, ok := c.info.Uses[id].(*types.Func); ok {
			key := callable{signature: fn.Type().(*types.Signature)}
			if shapes, source := c.callShapes[key]; source {
				c.callShapes[key] = append(shapes, instance.Type.(*types.Signature))
			}
		}
	}
	for _, selection := range c.info.Selections {
		if fn, ok := selection.Obj().(*types.Func); ok && selection.Kind() != types.FieldVal {
			origin := callable{signature: fn.Origin().Type().(*types.Signature)}
			if _, source := c.callShapes[origin]; source {
				key := callable{signature: origin.signature, explicitReceiver: selection.Kind() == types.MethodExpr}
				c.callShapes[key] = append(c.callShapes[key], selection.Type().(*types.Signature))
			}
		}
	}
	c.selectionEffects, c.interfaceEffects, c.receiverCalls = c.collectReceiverBindings()
	// Connect calls after all bodies are read: a callback may be passed through
	// several helpers before its code-producing closure is invoked.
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
					if slot == nil {
						continue
					}
					if pos < len(dests) && dests[pos] != nil && call.signature != nil && pos < call.signature.Results().Len() {
						want := callableSignature(call.signature.Results().At(pos).Type())
						have := callableSignature(sig.Results().At(pos).Type())
						if want != nil && have != nil && possibleCallType(want, have) {
							slot.edges = append(slot.edges, dests[pos])
							continue
						}
					}
					// Known identity doesn't prove coverage of the effective slot.
					slot.edges = append(slot.edges, unknown(call.pos))
				}
			}
		}
	}
	// Selector evidence is already carried by the exact graph. The only new
	// leaves in this phase are opaque unknowns, so an invocation that already
	// applied its constrained effects may still need opaque fallback later.
	processed := make([]struct{ unresolved, opaque bool }, len(c.calls))
	for changed := true; changed; {
		changed = false
		for i, call := range c.calls {
			state := &processed[i]
			if state.opaque {
				continue
			}
			leaves := c.resolve(call.function, map[*node]bool{})
			var constrained, opaque bool
			for _, v := range leaves {
				constrained = constrained || v.selection != nil
				opaque = opaque || v.unknown && v.selection == nil
			}
			opaque = opaque || !constrained && len(connected[i]) == 0
			if !state.unresolved && (constrained || opaque) {
				state.unresolved = true
				changed = true
				for _, slot := range call.results {
					if slot != nil {
						slot.edges = append(slot.edges, unknown(call.pos))
					}
				}
				if constrained {
					c.constrainedCall(call, leaves)
				}
			}
			if opaque {
				state.opaque = true
				changed = true
				c.unresolvedCall(call)
			}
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
func copyEnv(env *environment) *environment {
	return &environment{bindings: maps.Clone(env.bindings), recoveryExits: slices.Clone(env.recoveryExits)}
}

func (env *environment) includeRecoveries(branch *environment) {
	for _, exits := range branch.recoveryExits {
		if !slices.Contains(env.recoveryExits, exits) {
			env.recoveryExits = append(env.recoveryExits, exits)
		}
	}
}

func mergeEnv(dst *environment, branches ...*environment) {
	for _, branch := range branches {
		dst.includeRecoveries(branch)
		for key, v := range branch.bindings {
			if old := dst.bindings[key]; old != v {
				dst.bindings[key] = join(old, v)
			}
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

// For a present expression, nil means evaluation did not return.
func (c *census) expr(e ast.Expr, env *environment) *node {
	if e == nil {
		return nil
	}
	if tv := c.info.Types[e]; tv.Value != nil && tv.Value.Kind() == constant.String {
		return literal(constant.StringVal(tv.Value), e.Pos())
	}
	switch e := e.(type) {
	case *ast.Ident:
		obj := c.object(e)
		if n := env.bindings[obj]; n != nil {
			return c.readOperand(obj, n)
		}
		if p := c.params[obj]; p != nil {
			return c.readOperand(obj, p)
		}
		if fn, ok := obj.(*types.Func); ok && c.funcs[fn] != nil {
			return &node{functions: []callable{{signature: fn.Type().(*types.Signature)}}}
		}
		return unknown(e.Pos())
	case *ast.ParenExpr:
		return c.expr(e.X, env)
	case *ast.SelectorExpr:
		if c.expr(e.X, env) == nil {
			return nil
		}
		sel := c.info.Selections[e]
		if sel != nil && sel.Kind() == types.FieldVal {
			return c.field(sel.Obj())
		}
		if isDynamicSelection(sel) {
			return &node{values: []value{{pos: e.Pos(), unknown: true, selection: sel}}}
		}
		if fn, ok := c.info.Uses[e.Sel].(*types.Func); ok && c.funcs[fn.Origin()] != nil {
			return &node{functions: []callable{{signature: fn.Origin().Type().(*types.Signature), explicitReceiver: sel != nil && sel.Kind() == types.MethodExpr}}}
		}
		obj := c.qualifiedGlobal(e)
		if n := c.globals.bindings[obj]; n != nil {
			return c.readOperand(obj, n)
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
				} else if c.expr(kv.Key, env) == nil {
					return nil
				}
			} else if ok && i < st.NumFields() {
				field = st.Field(i)
			}
			v := c.expr(rhs, env)
			if v == nil {
				return nil
			}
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
		t := c.info.TypeOf(e.X)
		if e.Op == token.AND && (isString(t) || isFunction(t)) {
			// Taking the address of a tracked value permits unmodeled mutation.
			// Evaluate the destination once and attach uncertainty to it.
			target := c.assignmentTarget(e.X, env)
			if target.read == nil {
				return nil
			}
			if obj := target.object; obj != nil && !isGlobalVariable(obj) {
				// Escape uncertainty outlives ordinary replacement. Reuse the
				// lexical cell used for captures, without interpreting aliases.
				if c.captures[obj] == nil {
					c.captures[obj] = join(env.bindings[obj])
				}
				env.bindings[obj] = c.captures[obj]
			}
			c.writeAssignment(target, unknown(e.Pos()), env, false)
			return target.read
		}
		return c.expr(e.X, env)
	case *ast.BinaryExpr:
		if c.expr(e.X, env) == nil {
			return nil
		}
		if e.Op == token.LAND || e.Op == token.LOR {
			if left := c.info.Types[e.X].Value; left != nil {
				b := constant.BoolVal(left)
				if e.Op == token.LAND && !b || e.Op == token.LOR && b {
					break
				}
			} else {
				// The left operand has already run on both paths.
				right := copyEnv(env)
				if c.expr(e.Y, right) != nil {
					mergeEnv(env, right)
				}
				break
			}
		}
		if c.expr(e.Y, env) == nil {
			return nil
		}
	case *ast.IndexExpr:
		base := c.expr(e.X, env)
		if base == nil {
			return nil
		}
		if c.info.Types[e].IsValue() && isFunction(c.info.TypeOf(e.X)) {
			// A function base is instantiated, not indexed.
			return base
		}
		if c.expr(e.Index, env) == nil {
			return nil
		}
	case *ast.IndexListExpr:
		// Multiple indices are only used for type arguments.
		return c.expr(e.X, env)
	case *ast.SliceExpr:
		if !c.statementOperands(env, e.X, e.Low, e.High, e.Max) {
			return nil
		}
	case *ast.StarExpr:
		return c.expr(e.X, env)
	case *ast.TypeAssertExpr:
		if c.expr(e.X, env) == nil {
			return nil
		}
	case *ast.FuncLit:
		if c.inlineLiterals[e] {
			return &node{functions: []callable{{signature: c.info.TypeOf(e).(*types.Signature)}}}
		}
		// Closures capture variable cells, not the value at their declaration.
		ast.Inspect(e.Body, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			obj := c.info.Uses[id]
			if current := env.bindings[obj]; current != nil && !isGlobalVariable(obj) {
				if c.captures[obj] == nil {
					c.captures[obj] = join(current)
				}
				env.bindings[obj] = c.captures[obj]
			}
			return true
		})
		return c.literalBody(e, copyEnv(env), nil, nil)
	case *ast.KeyValueExpr:
		if !c.statementOperands(env, e.Key, e.Value) {
			return nil
		}
	}
	return unknown(e.Pos())
}

func (c *census) literalBody(e *ast.FuncLit, env *environment, args []*node, exits *paths) *node {
	sig := c.info.TypeOf(e).(*types.Signature)
	args = unpackResults(args, sig.Params().Len())
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		if i < len(args) && !(sig.Variadic() && i == sig.Params().Len()-1) {
			env.bindings[p] = args[i]
		}
		if c.params[p] == nil {
			c.params[p] = &node{}
		}
	}
	c.functionBody(e.Body, sig, env, exits)
	return &node{functions: []callable{{signature: sig}}}
}

func (c *census) call(e *ast.CallExpr, env *environment, synchronous bool) *node {
	// Evaluate calls inside the function operand before argument calls.
	// Ordinary reads retain possible capture effects through this phase.
	callee := ast.Unparen(e.Fun)
	lit, _ := callee.(*ast.FuncLit)
	if id, ok := callee.(*ast.Ident); ok {
		named := c.namedLiterals[c.info.Uses[id]]
		if c.inlineLiterals[named] {
			lit = named
		}
	}
	inline := lit != nil && synchronous
	var finish func()
	var fun *node
	if inline {
		finish = c.beginCallOperands()
	} else {
		finish = c.beginOperands()
		fun = c.expr(e.Fun, env)
		if fun == nil {
			finish()
			return nil
		}
	}
	args := c.operandValues(e.Args, env)
	finish()
	if args == nil {
		return nil
	}
	returns := true
	if inline {
		// A synchronously invoked literal runs after its arguments. Its
		// body reads the caller's current bindings, and only its returning
		// paths can write back to the caller.
		var exits paths
		fun = c.literalBody(lit, copyEnv(env), args, &exits)
		returns = len(exits) != 0
		joined := copyEnv(env)
		joinExits(joined, exits)
		for obj, before := range env.bindings {
			if after := joined.bindings[obj]; before != after {
				if c.operandEffects != nil {
					cell := c.operandEffect(obj)
					cell.edges = append(cell.edges, before, after)
				}
				env.bindings[obj] = after
			}
		}
	}
	if id, ok := callee.(*ast.Ident); synchronous && ok && c.info.Uses[id] == types.Universe.Lookup("panic") {
		// Each destination is the nearest recovering call on a possible path.
		for _, exits := range env.recoveryExits {
			*exits = append(*exits, copyEnv(env))
		}
		return nil
	}
	if c.info.Types[e.Fun].IsType() && len(args) == 1 {
		if isString(c.info.TypeOf(e)) && isString(c.info.TypeOf(e.Args[0])) {
			return args[0]
		}
		if isFunction(c.info.TypeOf(e)) && isFunction(c.info.TypeOf(e.Args[0])) {
			return args[0]
		}
		// Legal aggregate conversions connect type fields, even when the
		// converted value is subsequently forwarded through another helper.
		c.convertFields(c.info.TypeOf(e), c.info.TypeOf(e.Args[0]), false, map[[2]types.Type]bool{})
		return unknown(e.Pos())
	}
	if len(e.Args) == 1 && e.Ellipsis == token.NoPos && args[0] != nil && len(args[0].slots) > 1 {
		args = args[0].slots
	}
	argPositions := make([]token.Pos, len(args))
	for i := range argPositions {
		if len(args) == len(e.Args) {
			argPositions[i] = e.Args[i].Pos()
		} else {
			argPositions[i] = e.Args[0].Pos()
		}
	}
	call := invocation{function: fun, args: args, argPositions: argPositions, signature: callableSignature(c.info.TypeOf(e.Fun)), pos: e.Pos(), lparen: e.Lparen}
	result, slots := callResults(e.Pos(), c.info.TypeOf(e))
	call.results = slots
	c.calls = append(c.calls, call)
	if !returns {
		return nil
	}
	return result
}

// A deferred call can recover only in its own body. Keep a possible
// recovery exit when the deferred function cannot be resolved.
func (c *census) deferredRecovery(callee ast.Expr) recovery {
	var body *ast.BlockStmt
	switch fun := ast.Unparen(callee).(type) {
	case *ast.FuncLit:
		body = fun.Body
	case *ast.Ident:
		switch obj := c.info.Uses[fun].(type) {
		case *types.Builtin:
			return unrecovered
		case *types.Func:
			if decl := c.funcs[obj]; decl != nil {
				body = decl.Body
			}
		default:
			if lit := c.namedLiterals[obj]; lit != nil {
				body = lit.Body
			}
		}
	}
	if body == nil {
		return maybeRecovered
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && c.info.Uses[id] == types.Universe.Lookup("recover") {
			found = true
		}
		_, nested := n.(*ast.FuncLit)
		return !found && !nested
	})
	if !found {
		return unrecovered
	}
	var exits recovery
	fallthroughState := c.handlerFlow(body, unrecovered, &exits)
	return fallthroughState | exits
}

type recovery uint8

const (
	unrecovered recovery = 1 << iota
	recovered
	maybeRecovered = recovered | unrecovered
)

// handlerFlow follows the pending panic through the handler's ordinary
// statements. Early returns contribute to exits, separately from fallthrough.
func (c *census) handlerFlow(n ast.Node, state recovery, exits *recovery) recovery {
	if n == nil || state == 0 || *exits == maybeRecovered {
		return state
	}
	switch n := n.(type) {
	case *ast.BlockStmt:
		for _, stmt := range n.List {
			state = c.handlerFlow(stmt, state, exits)
		}
		return state
	case *ast.IfStmt:
		state = c.handlerFlow(n.Init, state, exits)
		state = c.handlerFlow(n.Cond, state, exits)
		if cond := c.info.Types[n.Cond].Value; cond != nil {
			if constant.BoolVal(cond) {
				return c.handlerFlow(n.Body, state, exits)
			}
			return c.handlerFlow(n.Else, state, exits)
		}
		yes := c.handlerFlow(n.Body, state, exits)
		return yes | c.handlerFlow(n.Else, state, exits)
	case *ast.ReturnStmt:
		for _, expr := range n.Results {
			state = c.handlerFlow(expr, state, exits)
		}
		*exits |= state
		return 0
	case *ast.ExprStmt:
		return c.handlerFlow(n.X, state, exits)
	case *ast.DeclStmt:
		if decl, ok := n.Decl.(*ast.GenDecl); ok && decl.Tok == token.VAR {
			for _, spec := range decl.Specs {
				for _, expr := range spec.(*ast.ValueSpec).Values {
					state = c.handlerFlow(expr, state, exits)
				}
			}
			return state
		}
	case *ast.AssignStmt:
		if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
			simple := true
			for _, dst := range n.Lhs {
				if _, ok := ast.Unparen(dst).(*ast.Ident); !ok {
					simple = false
				}
			}
			if simple {
				for _, expr := range n.Rhs {
					state = c.handlerFlow(expr, state, exits)
				}
				return state
			}
		}
	case *ast.CallExpr:
		if id, ok := ast.Unparen(n.Fun).(*ast.Ident); ok {
			switch c.info.Uses[id] {
			case types.Universe.Lookup("recover"):
				return recovered
			case types.Universe.Lookup("panic"):
				*exits |= unrecovered
				return 0
			}
		}
	case *ast.ParenExpr:
		return c.handlerFlow(n.X, state, exits)
	case *ast.UnaryExpr:
		if n.Op == token.NOT {
			return c.handlerFlow(n.X, state, exits)
		}
	case *ast.BinaryExpr:
		if (n.Op == token.EQL || n.Op == token.NEQ) && (c.info.Types[n.X].IsNil() || c.info.Types[n.Y].IsNil()) {
			state = c.handlerFlow(n.X, state, exits)
			return c.handlerFlow(n.Y, state, exits)
		}
	case *ast.BasicLit, *ast.Ident, *ast.EmptyStmt:
		return state
	}
	// The body contains recover, but unmodeled control flow or an opaque
	// operation can skip it or raise a new panic. Retain both destinations.
	*exits = maybeRecovered
	return 0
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

func (c *census) declaration(d *ast.GenDecl, env *environment) bool {
	if d.Tok != token.VAR {
		return true
	}
	for _, spec := range d.Specs {
		v := spec.(*ast.ValueSpec)
		lhs := make([]ast.Expr, len(v.Names))
		for i, name := range v.Names {
			lhs[i] = name
		}
		targets, values := c.assignmentOperands(lhs, v.Values, env)
		if targets == nil {
			return false
		}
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
	return true
}

// joinExits replaces only bindings visible at entry. With a single exit the
// original node identity is preserved, including live loop dependencies.
func joinExits(env *environment, exits paths) {
	if len(exits) == 0 {
		return
	}
	// Only continuing paths contribute recovery boundaries. Each path
	// may have replaced the entry boundary with a nearer handler.
	var continuation environment
	for _, exit := range exits {
		continuation.includeRecoveries(exit)
	}
	env.recoveryExits = continuation.recoveryExits
	for obj := range env.bindings {
		var merged *node
		for _, exit := range exits {
			if n := exit.bindings[obj]; merged == nil {
				merged = n
			} else if merged != n {
				merged = join(merged, n)
			}
		}
		env.bindings[obj] = merged
	}
}

func (c *census) block(b *ast.BlockStmt, env *environment) bool {
	for _, s := range b.List {
		if !c.stmt(s, env) && !c.jump.IsValid() {
			return false
		}
	}
	return true
}

// stmt reports whether control can reach the following statement.
func (c *census) stmt(s ast.Stmt, env *environment) bool {
	switch s := s.(type) {
	case *ast.BlockStmt:
		return c.block(s, env)
	case *ast.DeclStmt:
		if d, ok := s.Decl.(*ast.GenDecl); ok {
			return c.declaration(d, env)
		}
	case *ast.AssignStmt:
		// Resolve every destination and RHS before applying any write. A later
		// operand must not see a local replaced by an earlier assignment.
		targets, values := c.assignmentOperands(s.Lhs, s.Rhs, env)
		if targets == nil {
			return false
		}
		c.writeAssignments(targets, values, env, s.Tok != token.ASSIGN && s.Tok != token.DEFINE)
	case *ast.ExprStmt:
		return c.statementOperands(env, s.X)
	case *ast.ReturnStmt:
		finish := c.beginOperands()
		returned := c.operandValues(s.Results, env)
		finish()
		if returned == nil {
			return false
		}
		c.keepReturnedCallables(s, returned, env)
		if c.returnExits != nil {
			*c.returnExits = append(*c.returnExits, copyEnv(env))
		}
		return false
	case *ast.IfStmt:
		if !c.stmt(s.Init, env) || !c.statementOperands(env, s.Cond) {
			return false
		}
		yes, no := copyEnv(env), copyEnv(env)
		var exits paths
		if c.block(s.Body, yes) || c.jump.IsValid() {
			exits = append(exits, yes)
		}
		if c.stmt(s.Else, no) || c.jump.IsValid() {
			exits = append(exits, no)
		}
		joinExits(env, exits)
		return len(exits) > 0
	case *ast.SwitchStmt:
		if !c.stmt(s.Init, env) || !c.statementOperands(env, s.Tag) {
			return false
		}
		var branches paths
		c.breakExits = append(c.breakExits, &branches)
		hasDefault := false
		var fall *environment
		for _, item := range s.Body.List {
			cl := item.(*ast.CaseClause)
			branch := copyEnv(env)
			if fall != nil {
				mergeEnv(branch, fall)
			}
			fall = nil
			if len(cl.List) == 0 {
				hasDefault = true
			}
			c.statementOperands(branch, cl.List...)
			continues := c.block(&ast.BlockStmt{List: cl.Body}, branch)
			if len(cl.Body) > 0 {
				if last, ok := cl.Body[len(cl.Body)-1].(*ast.BranchStmt); ok && last.Tok == token.FALLTHROUGH {
					fall = branch
				}
			}
			if continues {
				branches = append(branches, branch)
			}
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		if !hasDefault {
			branches = append(branches, copyEnv(env))
		}
		joinExits(env, branches)
		return len(branches) > 0
	case *ast.BranchStmt:
		if s.Tok == token.BREAK && len(c.breakExits) > 0 {
			exits := c.breakExits[len(c.breakExits)-1]
			*exits = append(*exits, copyEnv(env))
		}
		if s.Tok == token.CONTINUE && len(c.loopContinues) > 0 {
			continues := c.loopContinues[len(c.loopContinues)-1]
			*continues = append(*continues, copyEnv(env))
		}
		return s.Tok == token.GOTO
	case *ast.RangeStmt:
		if !c.statementOperands(env, s.X) {
			return false
		}
		branch, headers := loopEnv(env)
		var continues paths
		c.loopContinues = append(c.loopContinues, &continues)
		exits := paths{headers}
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
		if targets != nil && c.block(s.Body, branch) {
			continues = append(continues, branch)
		}
		closeLoop(headers, continues)
		joinExits(env, exits)
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		c.loopContinues = c.loopContinues[:len(c.loopContinues)-1]
	case *ast.ForStmt:
		if !c.stmt(s.Init, env) {
			return false
		}
		branch, headers := loopEnv(env)
		if !c.statementOperands(branch, s.Cond) {
			return false
		}
		var continues paths
		c.loopContinues = append(c.loopContinues, &continues)
		var exits paths
		c.breakExits = append(c.breakExits, &exits)
		if s.Cond != nil {
			exits = append(exits, copyEnv(branch))
		}
		if c.block(s.Body, branch) {
			continues = append(continues, branch)
		}
		// Only a continuing path runs the post statement and reaches the header.
		if len(continues) > 0 {
			joinExits(branch, continues)
			if c.stmt(s.Post, branch) {
				closeLoop(headers, paths{branch})
			}
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		c.loopContinues = c.loopContinues[:len(c.loopContinues)-1]
		joinExits(env, exits)
		return len(exits) > 0
	case *ast.TypeSwitchStmt:
		if !c.stmt(s.Init, env) || !c.stmt(s.Assign, env) {
			return false
		}
		var exits paths
		c.breakExits = append(c.breakExits, &exits)
		hasDefault := false
		for _, item := range s.Body.List {
			cl := item.(*ast.CaseClause)
			branch := copyEnv(env)
			hasDefault = hasDefault || len(cl.List) == 0
			if c.block(&ast.BlockStmt{List: cl.Body}, branch) {
				exits = append(exits, branch)
			}
		}
		c.breakExits = c.breakExits[:len(c.breakExits)-1]
		if !hasDefault {
			exits = append(exits, copyEnv(env))
		}
		joinExits(env, exits)
		return len(exits) > 0
	case *ast.SelectStmt:
		return c.selectStmt(s, env)
	case *ast.GoStmt:
		return c.call(s.Call, env, false) != nil
	case *ast.DeferStmt:
		if c.call(s.Call, env, false) == nil {
			return false
		}
		if c.returnExits == nil {
			break
		}
		outcome := c.deferredRecovery(s.Call.Fun)
		if outcome == recovered && c.jump.IsValid() {
			// An untracked jump can skip registration.
			outcome = maybeRecovered
		}
		switch outcome {
		case recovered:
			env.recoveryExits = []*paths{c.returnExits}
		case maybeRecovered:
			if !slices.Contains(env.recoveryExits, c.returnExits) {
				env.recoveryExits = append(env.recoveryExits, c.returnExits)
			}
		}
	case *ast.SendStmt:
		return c.statementOperands(env, s.Chan, s.Value)
	case *ast.IncDecStmt:
		return c.assign(s.X, unknown(s.Pos()), env, true)
	case *ast.LabeledStmt:
		return c.stmt(s.Stmt, env)
	}
	return true
}

func (c *census) operandShapes(call invocation) []*types.Signature {
	if shapes := c.receiverCalls[call.lparen]; len(shapes) != 0 {
		return shapes
	}
	return []*types.Signature{call.signature}
}

// A selector bounds possible effects, even if no supplied method is found.
// Its bound signature is never used to admit unrelated implementations.
func (c *census) constrainedCall(call invocation, leaves []value) {
	if call.signature == nil {
		return
	}
	shapes := c.operandShapes(call)
	seen := map[callable]bool{}
	for _, leaf := range leaves {
		for _, effect := range c.selectionEffects[leaf.selection] {
			if slices.ContainsFunc(shapes, func(shape *types.Signature) bool { return possibleCallType(shape, effect.shape) }) {
				for fn := range effect.methods {
					if !seen[fn] {
						seen[fn] = true
						c.unknownArguments(call, fn)
					}
				}
			}
		}
	}
}

// unresolvedCall follows possible supplied callees' parameter dependencies,
// independent of whether they return a struct, interface, container or nothing.
// Signature compatibility bounds the candidates; it never establishes finite
// callable identity or connects unrelated result positions. Declaration
// parameters acquire uncertainty, not the passed arguments, even if their
// formal type is a type parameter. Only the existing graph carries effects.
func (c *census) unresolvedCall(call invocation) {
	if call.signature == nil {
		return
	}
	for fn, shapes := range c.callShapes {
		if !slices.ContainsFunc(shapes, func(shape *types.Signature) bool { return possibleCallType(call.signature, shape) }) {
			continue
		}
		c.unknownArguments(call, fn)
	}
	if len(c.interfaceEffects) == 0 {
		return
	}
	for _, shape := range c.operandShapes(call) {
		open := hasFreeTypeParam(shape)
		for _, effect := range c.interfaceEffects {
			// A symbolic selection from an unbound body cannot reopen a
			// closed call that failed the effective method-set check.
			if types.Identical(shape, effect.shape) || open && possibleCallType(shape, effect.shape) {
				for fn := range effect.methods {
					c.unknownArguments(call, fn)
				}
			}
		}
	}
}

func (c *census) unknownArguments(call invocation, fn callable) {
	offset := 0
	if fn.explicitReceiver {
		offset = 1
	}
	params := fn.signature.Params()
	for i := 0; i < params.Len() && i+offset < len(call.args); i++ {
		p := c.params[params.At(i)]
		p.edges = append(p.edges, unknown(call.argPositions[i+offset]))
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
	var callables []*node
	for i := 0; i < tup.Len(); i++ {
		if isFunction(tup.At(i).Type()) {
			if callables == nil {
				callables = make([]*node, tup.Len())
			}
			slots[i] = &node{}
			callables[i] = slots[i]
		} else {
			slots[i] = unknown(pos)
		}
	}
	return &node{slots: slots}, callables
}

func (c *census) keepReturnedCallables(ret *ast.ReturnStmt, values []*node, env *environment) {
	if c.current == nil {
		return
	}
	dests := c.results[c.current]
	results := c.current.Results()
	if len(ret.Results) == 0 {
		values = make([]*node, results.Len())
		for i := 0; i < results.Len(); i++ {
			values[i] = env.bindings[results.At(i)]
		}
	}
	positioned := unpackResults(values, results.Len())
	if len(positioned) != results.Len() {
		return
	}
	for i, value := range positioned {
		if value == nil || !isFunction(results.At(i).Type()) {
			continue
		}
		if dests == nil {
			dests = make([]*node, results.Len())
			c.results[c.current] = dests
		}
		if dests[i] == nil {
			dests[i] = &node{}
		}
		dests[i].edges = append(dests[i].edges, value)
	}
}

func (c *census) functionBody(body *ast.BlockStmt, sig *types.Signature, env *environment, exits *paths) {
	key := callable{signature: sig}
	c.callShapes[key] = nil
	if sig.TypeParams().Len() == 0 && sig.RecvTypeParams().Len() == 0 {
		c.callShapes[key] = []*types.Signature{sig}
	}
	// An ordinary read inside this function is ordered with respect to other
	// calls in its caller. Only binding changes flow back to caller operands.
	previousEffects := c.operandEffects
	c.operandEffects = nil
	previousReturns := c.returnExits
	c.returnExits = exits
	if exits == nil {
		// A separately analyzed callback does not unwind the current call.
		env.recoveryExits = nil
	}
	previousJump, previousLoops, previousExits, previousFn := c.jump, c.loopContinues, c.breakExits, c.current
	defer func() {
		c.jump = previousJump
		c.loopContinues = previousLoops
		c.breakExits = previousExits
		c.current = previousFn
		c.returnExits = previousReturns
		c.operandEffects = previousEffects
	}()
	c.jump = token.NoPos
	c.loopContinues = nil
	c.breakExits = nil
	c.current = sig
	hasSelect := false
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if _, ok := n.(*ast.SelectStmt); ok {
			hasSelect = true
		}
		if branch, ok := n.(*ast.BranchStmt); ok && (branch.Tok == token.GOTO || branch.Label != nil) {
			c.jump = branch.Pos()
		}
		return true
	})
	if hasSelect {
		c.indexSelectCalls(body)
	}
	for i := 0; i < sig.Params().Len(); i++ {
		p := sig.Params().At(i)
		if env.bindings[p] == nil {
			env.bindings[p] = c.params[p]
		}
	}
	for result := range sig.Results().Variables() {
		if result.Name() != "" && isString(result.Type()) {
			env.bindings[result] = literal("", result.Pos())
		} else if result.Name() != "" && isFunction(result.Type()) {
			env.bindings[result] = unknown(result.Pos())
		}
	}
	if c.block(body, env) && exits != nil {
		*exits = append(*exits, env)
	}
}

// A loop header joins entry and back-edge values. Emissions inside the body
// therefore include later iterations, not just the first lexical traversal.
func loopEnv(env *environment) (*environment, *environment) {
	headers := copyEnv(env)
	for key, v := range headers.bindings {
		headers.bindings[key] = join(v)
	}
	return copyEnv(headers), headers
}
func closeLoop(headers *environment, backEdges paths) {
	for _, back := range backEdges {
		headers.includeRecoveries(back)
		for key, header := range headers.bindings {
			header.edges = append(header.edges, back.bindings[key])
		}
	}
}
