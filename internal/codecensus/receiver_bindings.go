package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

type receiverEffect struct {
	shape   *types.Signature
	methods map[callable]bool
}

func isDynamicSelection(sel *types.Selection) bool {
	if sel == nil || sel.Kind() == types.FieldVal {
		return false
	}
	_, dynamic := methodReceiver(sel.Recv(), sel.Index()).Underlying().(*types.Interface)
	return dynamic
}

// The final index identifies the method, not an embedded field.
func methodReceiver(recv types.Type, index []int) types.Type {
	for _, field := range index[:len(index)-1] {
		recv = receiverBase(recv).Underlying().(*types.Struct).Field(field).Type()
	}
	return recv
}

type receiverEvidence struct {
	values     []types.Type
	instances  []*ast.Ident
	selections []*types.Selection
	calls      []*ast.CallExpr
}

type receiverBinder struct {
	params *types.TypeParamList
	receiverEvidence
	seen [][]types.Type
}

// collectReceiverBindings projects typed evidence, not the census flow graph.
// Each work item binds one source declaration to one observed argument tuple.
func (c *census) collectReceiverBindings() (map[*types.Selection][]receiverEffect, []receiverEffect, map[token.Pos][]*types.Signature) {
	hasDynamic := false
	for _, sel := range c.info.Selections {
		if isDynamicSelection(sel) {
			hasDynamic = true
			break
		}
	}
	if !hasDynamic {
		return nil, nil, nil
	}

	var closed receiverEvidence
	binders := map[*types.Func]*receiverBinder{}
	for _, files := range c.files {
		for _, file := range files {
			for _, decl := range file.Decls {
				body := &closed
				if f, ok := decl.(*ast.FuncDecl); ok && f.Body != nil {
					fn := c.info.Defs[f.Name].(*types.Func)
					sig := fn.Signature()
					params := sig.TypeParams()
					if sig.RecvTypeParams().Len() != 0 {
						params = sig.RecvTypeParams()
					}
					if params.Len() != 0 {
						binder := &receiverBinder{params: params}
						binders[fn] = binder
						body = &binder.receiverEvidence
					}
				}
				ast.Inspect(decl, func(node ast.Node) bool {
					if expr, ok := node.(ast.Expr); ok {
						tv := c.info.Types[expr]
						if tv.Type != nil {
							if tuple, ok := tv.Type.(*types.Tuple); ok {
								for slot := range tuple.Variables() {
									recordReceiverType(&closed, body, slot.Type(), tv.IsValue())
								}
							} else {
								recordReceiverType(&closed, body, tv.Type, tv.IsValue())
							}
						}
					}
					switch n := node.(type) {
					case *ast.Ident:
						if instance, ok := c.info.Instances[n]; ok {
							dst := &closed
							for arg := range instance.TypeArgs.Types() {
								if hasFreeTypeParam(arg) {
									dst = body
								} else {
									closed.values = append(closed.values, arg)
								}
							}
							dst.instances = append(dst.instances, n)
						}
					case *ast.SelectorExpr:
						if sel := c.info.Selections[n]; sel != nil && sel.Kind() != types.FieldVal {
							dst := &closed
							if hasFreeTypeParam(sel.Recv()) {
								dst = body
							}
							dst.selections = append(dst.selections, sel)
						}
					case *ast.CallExpr:
						if sig := callableSignature(c.info.TypeOf(n.Fun)); sig != nil && sig.Params().Len() > 0 &&
							hasFreeTypeParam(sig) {
							body.calls = append(body.calls, n)
						}
					}
					return true
				})
			}
		}
	}

	type workItem struct {
		binder *receiverBinder
		args   []types.Type
	}
	var work []workItem
	bind := func(fn *types.Func, args []types.Type) {
		binder := binders[fn.Origin()]
		if binder == nil || len(args) != binder.params.Len() || slices.ContainsFunc(args, hasFreeTypeParam) {
			return
		}
		if slices.ContainsFunc(binder.seen, func(seen []types.Type) bool {
			return slices.EqualFunc(seen, args, types.Identical)
		}) {
			return
		}
		binder.seen = append(binder.seen, args)
		work = append(work, workItem{binder, args})
	}
	bindMethod := func(method *types.Func, recv types.Type) {
		if named, ok := receiverBase(recv).(*types.Named); ok && named.TypeArgs().Len() != 0 {
			bind(method, slices.Collect(named.TypeArgs().Types()))
		}
	}

	receivers := map[*types.Named][]types.Type{}
	addReceiver := func(t types.Type) {
		var key *types.Named
		switch base := receiverBase(t).(type) {
		case *types.Named:
			if _, dynamic := base.Underlying().(*types.Interface); dynamic || isUninstantiated(base) {
				return
			}
			key = base.Origin()
		case *types.Struct:
			// An unnamed struct may also promote an embedded method.
		default:
			return
		}
		if slices.ContainsFunc(receivers[key], func(old types.Type) bool { return types.Identical(old, t) }) {
			return
		}
		receivers[key] = append(receivers[key], t)
		if !hasFreeTypeParam(t) {
			// The method object carries its declaring receiver, which may
			// differ from t when a generic method is promoted.
			set := types.NewMethodSet(t)
			for i := 0; i < set.Len(); i++ {
				method := set.At(i).Obj().(*types.Func)
				if recv := method.Signature().Recv(); recv != nil {
					bindMethod(method, recv.Type())
				}
			}
		}
	}
	// Preserve the ordinary declaration evidence. Generic declarations alone
	// do not witness a concrete type or its pointer form.
	for _, obj := range c.info.Defs {
		if name, ok := obj.(*types.TypeName); ok && !name.IsAlias() {
			if named, ok := name.Type().(*types.Named); ok && !isUninstantiated(named) && !hasFreeTypeParam(named) {
				addReceiver(named)
				addReceiver(types.NewPointer(named))
			}
		}
	}

	type effectiveSelection struct {
		recv  types.Type
		shape *types.Signature
	}
	selections := map[*types.Selection][]effectiveSelection{}
	calls := map[token.Pos][]*types.Signature{}
	ctx := types.NewContext()
	record := func(evidence *receiverEvidence, bindings typeBindings) {
		for _, t := range evidence.values {
			addReceiver(bindings.project(t))
		}
		for _, id := range evidence.instances {
			args := slices.Collect(c.info.Instances[id].TypeArgs.Types())
			for i, t := range args {
				args[i] = bindings.project(t)
				addReceiver(args[i])
			}
			if fn, ok := c.info.Uses[id].(*types.Func); ok {
				bind(fn, args)
			}
		}
		for _, sel := range evidence.selections {
			fn := sel.Obj().(*types.Func)
			if isDynamicSelection(sel) {
				effective := effectiveSelection{bindings.project(sel.Recv()), bindings.project(sel.Type()).(*types.Signature)}
				if !slices.ContainsFunc(selections[sel], func(old effectiveSelection) bool {
					return types.Identical(old.recv, effective.recv) && types.Identical(old.shape, effective.shape)
				}) {
					selections[sel] = append(selections[sel], effective)
				}
			} else if recv := fn.Signature().Recv(); recv != nil {
				bindMethod(fn, bindings.project(recv.Type()))
			}
		}
		if len(bindings.args) != 0 {
			for _, call := range evidence.calls {
				sig := callableSignature(c.info.TypeOf(call.Fun))
				shape := bindings.project(sig).(*types.Signature)
				pos := call.Lparen
				if !slices.ContainsFunc(calls[pos], func(old *types.Signature) bool { return types.Identical(old, shape) }) {
					calls[pos] = append(calls[pos], shape)
				}
			}
		}
	}
	record(&closed, typeBindings{})
	for i := 0; i < len(work); i++ {
		item := work[i]
		args := make(map[*types.TypeParam]types.Type, len(item.args))
		for j, arg := range item.args {
			args[item.binder.params.At(j)] = arg
		}
		record(&item.binder.receiverEvidence, typeBindings{
			context: ctx, args: args, locals: map[*types.Named]*types.Named{},
		})
	}
	// Keep symbolic effects only for declarations without observed bindings.
	for _, binder := range binders {
		if len(binder.seen) == 0 {
			record(&binder.receiverEvidence, typeBindings{})
		}
	}

	projected := map[*types.Selection][]receiverEffect{}
	var expressions []receiverEffect
	for sel, alternatives := range selections {
		for _, alt := range alternatives {
			methods := c.projectedMethods(sel, alt.recv, receivers)
			effect := receiverEffect{alt.shape, methods}
			projected[sel] = append(projected[sel], effect)
			if sel.Kind() == types.MethodExpr {
				// An opaque method expression still carries its receiver in
				// the first formal. Never catalog a bound signature here.
				expressions = append(expressions, effect)
			}
		}
	}
	return projected, expressions, calls
}

func (c *census) projectedMethods(sel *types.Selection, recv types.Type, receivers map[*types.Named][]types.Type) map[callable]bool {
	if _, param := types.Unalias(sel.Recv()).(*types.TypeParam); !param {
		recv = methodReceiver(recv, sel.Index())
	}
	selected := sel.Obj()
	methods := map[callable]bool{}
	// The selected method is fixed for this walk. Remember interface method
	// sets, so following an embedded interface can still reach other exits.
	var visited []*types.Interface
	var dispatch func(types.Type)
	admit := func(t types.Type, iface *types.Interface, open bool) {
		obj, index, _ := types.LookupFieldOrMethod(t, false, selected.Pkg(), selected.Name())
		fn, ok := obj.(*types.Func)
		// Most witnessed forms don't even have the selected method. Avoid
		// a full interface check for those, but require it for admission.
		if !ok || iface != nil && !(types.Implements(t, iface) || open && possibleMethodSet(t, iface)) {
			return
		}
		if field := methodReceiver(t, index); field != t {
			if _, dynamic := field.Underlying().(*types.Interface); dynamic {
				dispatch(field)
				return
			}
		}
		origin := fn.Origin().Signature()
		if _, source := c.callShapes[callable{signature: origin}]; source {
			methods[callable{signature: origin, explicitReceiver: sel.Kind() == types.MethodExpr}] = true
		}
	}
	dispatch = func(t types.Type) {
		iface, dynamic := t.Underlying().(*types.Interface)
		if !dynamic {
			// A type parameter may project to concrete. Use its own method
			// path, not the index in the original constraint.
			admit(t, nil, false)
			return
		}
		if slices.ContainsFunc(visited, func(old *types.Interface) bool { return types.Identical(old, iface) }) {
			return
		}
		visited = append(visited, iface)
		open := iface.IsMethodSet() && hasFreeTypeParam(iface)
		for _, candidates := range receivers {
			for _, candidate := range candidates {
				admit(candidate, iface, open)
			}
		}
	}
	dispatch(recv)
	return methods
}

func receiverBase(t types.Type) types.Type {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		return types.Unalias(ptr.Elem())
	}
	return t
}

func isUninstantiated(named *types.Named) bool {
	return named.TypeParams().Len() != 0 && named.TypeArgs().Len() == 0
}

func recordReceiverType(closed, body *receiverEvidence, t types.Type, value bool) {
	switch receiverBase(t).(type) {
	case *types.Named, *types.Struct, *types.TypeParam:
		if !hasFreeTypeParam(t) {
			closed.values = append(closed.values, t)
		} else if value {
			body.values = append(body.values, t)
		}
	}
}

func possibleMethodSet(recv types.Type, iface *types.Interface) bool {
	for want := range iface.Methods() {
		obj, _, _ := types.LookupFieldOrMethod(recv, false, want.Pkg(), want.Name())
		if have, ok := obj.(*types.Func); !ok || !possibleCallType(want.Type(), have.Type()) {
			return false
		}
	}
	return true
}
