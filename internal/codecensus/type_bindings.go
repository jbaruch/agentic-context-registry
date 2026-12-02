package codecensus

import "go/types"

// typeBindings projects free parameters by declaration identity. In
// particular, projecting *R never adds a pointer form to evidence for R.
type typeBindings struct {
	context *types.Context
	args    map[*types.TypeParam]types.Type
	locals  map[*types.Named]*types.Named
}

func (b typeBindings) project(t types.Type) types.Type {
	if len(b.args) == 0 || !hasFreeTypeParam(t) {
		return t
	}
	switch t := t.(type) {
	case *types.TypeParam:
		if arg := b.args[t]; arg != nil {
			return arg
		}
	case *types.Named:
		if t.TypeArgs().Len() != 0 {
			args := make([]types.Type, t.TypeArgs().Len())
			for i := range args {
				args[i] = b.project(t.TypeArgs().At(i))
			}
			// These arguments come from checked instances and bindings.
			// With validation disabled, Instantiate cannot return an error.
			instance, _ := types.Instantiate(b.context, t.Origin(), args, false)
			t = instance.(*types.Named)
			if !hasFreeTypeParam(t) {
				return t
			}
		}
		if !isLocalNamed(t) {
			return t
		}
		if local := b.locals[t]; local != nil {
			return local
		}
		// Preserve named identity within this binding, including recursive
		// references. Local Go types declare no methods of their own.
		obj := t.Obj()
		local := types.NewNamed(types.NewTypeName(obj.Pos(), obj.Pkg(), obj.Name(), nil), nil, nil)
		b.locals[t] = local
		local.SetUnderlying(b.project(t.Underlying()))
		return local
	case *types.Alias:
		return b.project(t.Rhs())
	case *types.Pointer:
		return types.NewPointer(b.project(t.Elem()))
	case *types.Array:
		return types.NewArray(b.project(t.Elem()), t.Len())
	case *types.Slice:
		return types.NewSlice(b.project(t.Elem()))
	case *types.Map:
		return types.NewMap(b.project(t.Key()), b.project(t.Elem()))
	case *types.Chan:
		return types.NewChan(t.Dir(), b.project(t.Elem()))
	case *types.Signature:
		// Selection and call shapes compare parameters and results, not
		// the implicit method receiver.
		return types.NewSignatureType(nil, nil, nil, b.tuple(t.Params()), b.tuple(t.Results()), t.Variadic())
	case *types.Struct:
		fields := make([]*types.Var, t.NumFields())
		tags := make([]string, len(fields))
		for i := range fields {
			field := t.Field(i)
			fields[i] = types.NewField(field.Pos(), field.Pkg(), field.Name(), b.project(field.Type()), field.Embedded())
			tags[i] = t.Tag(i)
		}
		return types.NewStruct(fields, tags)
	case *types.Interface:
		methods := make([]*types.Func, t.NumExplicitMethods())
		for i := range methods {
			m := t.ExplicitMethod(i)
			methods[i] = types.NewFunc(m.Pos(), m.Pkg(), m.Name(), b.project(m.Type()).(*types.Signature))
		}
		embedded := make([]types.Type, t.NumEmbeddeds())
		for i := range embedded {
			embedded[i] = b.project(t.EmbeddedType(i))
		}
		return types.NewInterfaceType(methods, embedded).Complete()
	case *types.Union:
		terms := make([]*types.Term, t.Len())
		for i := range terms {
			term := t.Term(i)
			terms[i] = types.NewTerm(term.Tilde(), b.project(term.Type()))
		}
		return types.NewUnion(terms)
	}
	return t
}

func (b typeBindings) tuple(t *types.Tuple) *types.Tuple {
	if !hasFreeTypeParam(t) {
		return t
	}
	vars := make([]*types.Var, t.Len())
	for i := range vars {
		v := t.At(i)
		vars[i] = types.NewVar(v.Pos(), v.Pkg(), v.Name(), b.project(v.Type()))
	}
	return types.NewTuple(vars...)
}
