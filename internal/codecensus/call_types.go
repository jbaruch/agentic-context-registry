package codecensus

import "go/types"

func isFunction(t types.Type) bool { return callableSignature(t) != nil }

// A type parameter is callable only when its constraint certifies one
// signature. Embedded terms supply candidates, not proof: intersections can
// exclude a term or restrict a union to one callable signature.
func callableSignature(t types.Type) *types.Signature {
	if t == nil {
		return nil
	}
	if sig, ok := t.Underlying().(*types.Signature); ok {
		return sig
	}
	param, ok := types.Unalias(t).(*types.TypeParam)
	if !ok {
		return nil
	}
	var find func(types.Type) *types.Signature
	find = func(term types.Type) *types.Signature {
		switch u := term.Underlying().(type) {
		case *types.Signature:
			if types.AssignableTo(param, u) {
				return u
			}
		case *types.Interface:
			for i := 0; i < u.NumEmbeddeds(); i++ {
				if sig := find(u.EmbeddedType(i)); sig != nil {
					return sig
				}
			}
		case *types.Union:
			for i := 0; i < u.Len(); i++ {
				if sig := find(u.Term(i).Type()); sig != nil {
					return sig
				}
			}
		}
		return nil
	}
	return find(param.Constraint())
}

// Openness includes a local named type's captured parameters, but not
// implicit method receivers or a type parameter's constraint.
func hasFreeTypeParam(t types.Type) bool {
	return containsTypeParam(t, nil)
}

func containsTypeParam(t types.Type, visited map[*types.Named]bool) bool {
	switch t := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Signature:
		return containsTypeParam(t.Params(), visited) || containsTypeParam(t.Results(), visited)
	case *types.Tuple:
		for v := range t.Variables() {
			if containsTypeParam(v.Type(), visited) {
				return true
			}
		}
	case *types.Alias:
		return containsTypeParam(t.Rhs(), visited)
	case *types.Named:
		for arg := range t.TypeArgs().Types() {
			if containsTypeParam(arg, visited) {
				return true
			}
		}
		// A local declaration can capture an enclosing type parameter
		// without listing it in its own type arguments.
		if isLocalNamed(t) && !isUninstantiated(t) && !visited[t] {
			if visited == nil {
				visited = map[*types.Named]bool{}
			}
			visited[t] = true
			return containsTypeParam(t.Underlying(), visited)
		}
	case *types.Map:
		return containsTypeParam(t.Key(), visited) || containsTypeParam(t.Elem(), visited)
	case interface{ Elem() types.Type }: // pointer, array, slice, channel
		return containsTypeParam(t.Elem(), visited)
	case *types.Struct:
		for field := range t.Fields() {
			if containsTypeParam(field.Type(), visited) {
				return true
			}
		}
	case *types.Interface:
		for method := range t.Methods() {
			if containsTypeParam(method.Type(), visited) {
				return true
			}
		}
		for i := 0; i < t.NumEmbeddeds(); i++ {
			if containsTypeParam(t.EmbeddedType(i), visited) {
				return true
			}
		}
	case *types.Union:
		for i := 0; i < t.Len(); i++ {
			if containsTypeParam(t.Term(i).Type(), visited) {
				return true
			}
		}
	}
	return false
}

func isLocalNamed(t *types.Named) bool {
	obj := t.Obj()
	return obj.Pkg() != nil && obj.Parent() != nil && obj.Parent() != obj.Pkg().Scope()
}

// Concrete shapes must be identical. Observed symbolic shapes can come from
// different generic binders. Rule out fixed differences without trying to
// infer substitutions for their free type parameters.
func possibleCallType(a, b types.Type) bool {
	if types.Identical(a, b) {
		return true
	}
	a, b = types.Unalias(a), types.Unalias(b)
	if _, free := a.(*types.TypeParam); free {
		return true
	}
	if _, free := b.(*types.TypeParam); free {
		return true
	}
	switch a := a.(type) {
	case *types.Signature:
		b, ok := b.(*types.Signature)
		return ok && a.Variadic() == b.Variadic() &&
			possibleCallType(a.Params(), b.Params()) && possibleCallType(a.Results(), b.Results())
	case *types.Tuple:
		b, ok := b.(*types.Tuple)
		if !ok || a.Len() != b.Len() {
			return false
		}
		for i := 0; i < a.Len(); i++ {
			if !possibleCallType(a.At(i).Type(), b.At(i).Type()) {
				return false
			}
		}
		return true
	case *types.Named:
		b, ok := b.(*types.Named)
		if !ok || a.Origin() != b.Origin() || a.TypeArgs().Len() != b.TypeArgs().Len() {
			return false
		}
		for i := 0; i < a.TypeArgs().Len(); i++ {
			if !possibleCallType(a.TypeArgs().At(i), b.TypeArgs().At(i)) {
				return false
			}
		}
		return true
	case *types.Pointer:
		b, ok := b.(*types.Pointer)
		return ok && possibleCallType(a.Elem(), b.Elem())
	case *types.Slice:
		b, ok := b.(*types.Slice)
		return ok && possibleCallType(a.Elem(), b.Elem())
	case *types.Array:
		b, ok := b.(*types.Array)
		return ok && a.Len() == b.Len() && possibleCallType(a.Elem(), b.Elem())
	case *types.Map:
		b, ok := b.(*types.Map)
		return ok && possibleCallType(a.Key(), b.Key()) && possibleCallType(a.Elem(), b.Elem())
	case *types.Chan:
		b, ok := b.(*types.Chan)
		return ok && a.Dir() == b.Dir() && possibleCallType(a.Elem(), b.Elem())
	case *types.Struct:
		b, ok := b.(*types.Struct)
		if !ok || a.NumFields() != b.NumFields() {
			return false
		}
		for i := 0; i < a.NumFields(); i++ {
			x, y := a.Field(i), b.Field(i)
			if x.Id() != y.Id() || x.Embedded() != y.Embedded() || a.Tag(i) != b.Tag(i) ||
				!possibleCallType(x.Type(), y.Type()) {
				return false
			}
		}
		return true
	case *types.Interface:
		b, ok := b.(*types.Interface)
		if !ok || !a.IsMethodSet() || !b.IsMethodSet() || a.NumMethods() != b.NumMethods() {
			return false
		}
		for i := 0; i < a.NumMethods(); i++ {
			x, y := a.Method(i), b.Method(i)
			if x.Id() != y.Id() || !possibleCallType(x.Type(), y.Type()) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
