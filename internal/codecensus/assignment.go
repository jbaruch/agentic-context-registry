package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
)

// Operand reads retain their value dependency and any capture cell introduced
// while evaluating sibling operands. Go does not order ordinary variable reads
// relative to independent calls. A shallow env copy, or storing a callee node
// before an argument creates its capture, would lose that possible dependency.
func (c *census) beginOperands() func() {
	if c.operandEffects != nil {
		return func() {}
	}
	return c.beginCallOperands()
}

func (c *census) beginCallOperands() func() {
	outer := c.operandEffects
	effects := map[types.Object]*node{}
	c.operandEffects = effects
	return func() {
		c.operandEffects = outer
		for obj, effect := range effects {
			if cell := c.captures[obj]; cell != nil {
				effect.edges = append(effect.edges, cell)
			}
			if outer != nil {
				// An argument can see earlier operand effects. Freeze those
				// dependencies before the callee executes, while retaining this
				// argument's own effects for other operands in the caller.
				parent := c.operandEffect(obj)
				effect.edges = append(effect.edges, parent.edges...)
				parent.edges = []*node{effect}
			}
		}
	}
}

func (c *census) operandEffect(obj types.Object) *node {
	if c.operandEffects[obj] == nil {
		c.operandEffects[obj] = &node{}
	}
	return c.operandEffects[obj]
}

func (c *census) readOperand(obj types.Object, current *node) *node {
	if c.operandEffects == nil || (!isString(obj.Type()) && !isFunction(obj.Type())) {
		return current
	}
	return join(current, c.operandEffect(obj))
}

// assignmentTarget is an evaluated destination, not syntax to revisit. read is
// the dependency observed while evaluating it; object/field identify supported
// writes. The graph's shared field/capture summaries keep their existing joins.
// A snapshot of the environment alone would still share those mutable nodes.
type assignmentTarget struct {
	pos     token.Pos
	object  types.Object
	field   *node
	read    *node
	tracked bool
}

func (c *census) assignmentTarget(lhs ast.Expr, env *environment) assignmentTarget {
	lhs = ast.Unparen(lhs)
	target := assignmentTarget{
		pos:     lhs.Pos(),
		tracked: isString(c.info.TypeOf(lhs)) || isFunction(c.info.TypeOf(lhs)),
	}
	// Even an aggregate target can evaluate code-emitting calls or conversions
	// that connect tracked fields. Evaluate these before all assignment writes.
	target.read = c.expr(lhs, env)
	if !target.tracked {
		return target
	}
	switch lhs := lhs.(type) {
	case *ast.Ident:
		target.object = c.object(lhs)
	case *ast.SelectorExpr:
		if sel := c.info.Selections[lhs]; sel != nil && sel.Kind() == types.FieldVal {
			target.field = c.field(sel.Obj())
		} else {
			target.object = c.qualifiedGlobal(lhs)
		}
	}
	return target
}

func (c *census) assignmentTargets(lhs []ast.Expr, env *environment) []assignmentTarget {
	targets := make([]assignmentTarget, len(lhs))
	for i, expr := range lhs {
		targets[i] = c.assignmentTarget(expr, env)
		if targets[i].read == nil {
			return nil
		}
	}
	return targets
}

// An assignment writes nothing if evaluation of a destination or value stops.
func (c *census) assignmentOperands(lhs, rhs []ast.Expr, env *environment) ([]assignmentTarget, []*node) {
	finish := c.beginOperands()
	defer finish()
	targets := c.assignmentTargets(lhs, env)
	if targets == nil {
		return nil, nil
	}
	values := c.operandValues(rhs, env)
	if values == nil {
		return nil, nil
	}
	return targets, values
}

func (c *census) operandValues(expressions []ast.Expr, env *environment) []*node {
	values := make([]*node, len(expressions))
	for i, e := range expressions {
		values[i] = c.expr(e, env)
		if values[i] == nil {
			return nil
		}
	}
	return values
}

func (c *census) writeAssignments(targets []assignmentTarget, values []*node, env *environment, compound bool) {
	values = unpackResults(values, len(targets))
	for i, target := range targets {
		v := unknown(target.pos)
		if i < len(values) {
			v = values[i]
		}
		c.writeAssignment(target, v, env, compound)
	}
}

// No expression evaluation belongs here: writes run only after operand
// evaluation. Shared graph joins do not erase an already evaluated dependency.
func (c *census) writeAssignment(target assignmentTarget, v *node, env *environment, compound bool) {
	if !target.tracked {
		return
	}
	if compound {
		v = unknown(target.pos)
	}
	if c.jump.IsValid() {
		v = join(v, unknown(c.jump))
	}
	if obj := target.object; obj != nil {
		if cell := c.captures[obj]; cell != nil {
			cell.edges = append(cell.edges, v)
			env.bindings[obj] = cell
		} else if isGlobalVariable(obj) {
			n := c.globals.bindings[obj]
			if n == nil {
				n = &node{}
				c.globals.bindings[obj] = n
			}
			n.edges = append(n.edges, v)
			env.bindings[obj] = n
		} else {
			env.bindings[obj] = v
		}
	} else if target.field != nil {
		target.field.edges = append(target.field.edges, v)
	} else if target.read != nil {
		// Unsupported indirect string/function writes invalidate the dependency
		// resolved during evaluation, rather than traversing in the changed env.
		target.read.edges = append(target.read.edges, unknown(target.pos))
	}
}

func (c *census) assign(lhs ast.Expr, v *node, env *environment, compound bool) bool {
	finish := c.beginOperands()
	target := c.assignmentTarget(lhs, env)
	finish()
	if target.read == nil {
		return false
	}
	c.writeAssignment(target, v, env, compound)
	return true
}

// Package variables have one shared destination across all supplied bodies.
// They must never be split into a function's lexical capture cell.
func isGlobalVariable(obj types.Object) bool {
	_, ok := obj.(*types.Var)
	return ok && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

// A qualified package variable is a Uses entry, not a Selection. Only
// supplied packages share the object identity used by our global cells.
func (c *census) qualifiedGlobal(e *ast.SelectorExpr) types.Object {
	obj := c.info.Uses[e.Sel]
	if c.info.Selections[e] == nil && isGlobalVariable(obj) && c.packages[obj.Pkg().Path()] == obj.Pkg() {
		return obj
	}
	return nil
}

// Statement operands close dependencies before any following body or write.
// A nested call contributes its reads to this phase without re-evaluation.
func (c *census) statementOperands(env *environment, expressions ...ast.Expr) bool {
	finish := c.beginOperands()
	defer finish()
	for _, expression := range expressions {
		if expression != nil && c.expr(expression, env) == nil {
			return false
		}
	}
	return true
}
