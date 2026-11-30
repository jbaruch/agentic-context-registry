package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
)

type operands struct {
	reads   map[types.Object][]*node
	effects map[types.Object][]*node
}

type localWrite struct {
	live                  *capture
	before, value, result *node
}

type callEffect struct {
	live  *capture
	delta *node
}

type effectEdge struct {
	destination, source *node
}

func (state *capture) visit(enclosing bool, see func(*capture)) {
	seen := map[*capture]bool{}
	var walk func(*capture)
	walk = func(next *capture) {
		if next == nil || seen[next] {
			return
		}
		seen[next] = true
		see(next)
		for _, parent := range next.parents {
			walk(parent)
		}
		if enclosing {
			walk(next.enclosing)
		}
	}
	walk(state)
}

// Resolve membership after walking the bodies, when each loop header has its
// back edge. Call write deltas are linked by the known-callee fixed point.
func (c *census) linkCaptures() []map[*types.Signature][]effectEdge {
	for _, write := range c.localWrites {
		weak := false
		write.live.visit(false, func(live *capture) {
			weak = weak || live.escaped || live.reader != nil
			if live.reader != nil {
				live.reader.edges = append(live.reader.edges, write.value)
			}
		})
		if weak {
			write.result.edges = append(write.result.edges, write.before)
		}
	}
	effects := make([]map[*types.Signature][]effectEdge, len(c.calls))
	for i, call := range c.calls {
		for _, effect := range call.effects {
			effect.live.visit(false, func(live *capture) {
				if live.reader != nil {
					live.reader.edges = append(live.reader.edges, effect.delta)
				}
			})
			effect.live.visit(true, func(live *capture) {
				if writes := live.delayed; writes.function != nil {
					if effects[i] == nil {
						effects[i] = map[*types.Signature][]effectEdge{}
					}
					effects[i][writes.function] = append(effects[i][writes.function], effectEdge{effect.delta, writes.value})
				}
			})
		}
	}
	return effects
}

// Ordinary reads may float relative to sibling operand calls. Collect the
// lexical versions those calls can produce, not the live capture summaries.
func (c *census) beginOperands() func() {
	outer := c.operands
	group := &operands{reads: map[types.Object][]*node{}}
	if outer != nil {
		group.effects = outer.effects
	} else {
		group.effects = map[types.Object][]*node{}
	}
	c.operands = group
	return func() {
		for obj, reads := range group.reads {
			for _, read := range reads {
				read.edges = append(read.edges, group.effects[obj]...)
			}
		}
		c.operands = outer
	}
}

func (c *census) readOperand(obj types.Object, current *node) *node {
	if c.operands == nil || (!isString(obj.Type()) && !isFunction(obj.Type())) {
		return current
	}
	read := join(current)
	c.operands.reads[obj] = append(c.operands.reads[obj], read)
	return read
}

func (c *census) setLocal(env *scope, obj types.Object, v *node) {
	if before := env.values[obj]; c.operands != nil && before != nil && before != v {
		c.operands.effects[obj] = append(c.operands.effects[obj], before, v)
	}
	env.values[obj] = v
}

// assignmentTarget is an evaluated destination, not syntax to revisit. read is
// the dependency observed while evaluating it; object/field identify supported
// writes. The graph's shared field summaries keep their existing joins.
type assignmentTarget struct {
	pos     token.Pos
	object  types.Object
	field   *node
	read    *node
	tracked bool
}

func (c *census) assignmentTarget(lhs ast.Expr, env *scope) assignmentTarget {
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
		} else if obj := c.info.Uses[lhs.Sel]; isGlobalVariable(obj) && c.packages[obj.Pkg().Path()] != nil {
			// A qualified package variable is a Uses entry, not a field
			// Selection. Keep the identity its owning package's readers use.
			target.object = obj
		}
	}
	return target
}

func (c *census) assignmentTargets(lhs []ast.Expr, env *scope) []assignmentTarget {
	targets := make([]assignmentTarget, len(lhs))
	for i, expr := range lhs {
		targets[i] = c.assignmentTarget(expr, env)
	}
	return targets
}

func (c *census) writeAssignments(targets []assignmentTarget, values []*node, env *scope, compound bool) {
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
func (c *census) writeAssignment(target assignmentTarget, v *node, env *scope, compound bool) {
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
		if isGlobalVariable(obj) {
			n := c.globals[obj]
			if n == nil {
				n = &node{}
				c.globals[obj] = n
			}
			n.edges = append(n.edges, v)
			env.values[obj] = n
		} else {
			if live := env.captures[obj]; live != nil {
				result := join(v)
				c.localWrites = append(c.localWrites, localWrite{live, env.values[obj], v, result})
				v = result
			}
			c.setLocal(env, obj, v)
		}
	} else if target.field != nil {
		target.field.edges = append(target.field.edges, v)
	} else if target.read != nil {
		// Unsupported indirect string/function writes invalidate the dependency
		// resolved during evaluation, rather than traversing in the changed env.
		target.read.edges = append(target.read.edges, unknown(target.pos))
	}
}

func (c *census) assign(lhs ast.Expr, v *node, env *scope, compound bool) {
	finish := c.beginOperands()
	target := c.assignmentTarget(lhs, env)
	finish()
	c.writeAssignment(target, v, env, compound)
}

// Package variables have one shared destination across all supplied bodies.
// They must never be split into a function's lexical capture cell.
func isGlobalVariable(obj types.Object) bool {
	_, ok := obj.(*types.Var)
	return ok && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

// Statement operands close dependencies before any following body or write.
// A nested call may add effects here, but its argument reads are consumed.
func (c *census) statementOperands(env *scope, expressions ...ast.Expr) {
	finish := c.beginOperands()
	for _, expression := range expressions {
		c.expr(expression, env)
	}
	finish()
}
