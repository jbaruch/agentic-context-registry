package codecensus

import (
	"go/ast"
	"go/token"
	"go/types"
)

func (c *census) selectStmt(s *ast.SelectStmt, env *environment) bool {
	// All communications evaluate their channel and send operands once, in
	// source order, before dispatch. No receive destination is evaluated yet.
	for _, item := range s.Body.List {
		switch comm := item.(*ast.CommClause).Comm.(type) {
		case *ast.SendStmt:
			if !c.statementOperands(env, comm.Chan) || !c.statementOperands(env, comm.Value) {
				return false
			}
		case *ast.ExprStmt:
			if !c.statementOperands(env, ast.Unparen(comm.X).(*ast.UnaryExpr).X) {
				return false
			}
		case *ast.AssignStmt:
			if !c.statementOperands(env, ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr).X) {
				return false
			}
		}
	}

	var exits paths
	c.breakExits = append(c.breakExits, &exits)
	for _, item := range s.Body.List {
		cl := item.(*ast.CommClause)
		branch := copyEnv(env)
		if assign, ok := cl.Comm.(*ast.AssignStmt); ok {
			finish := c.beginOperands()
			targets := c.assignmentTargets(assign.Lhs, branch)
			finish()
			if targets == nil {
				continue
			}
			c.writeAssignments(targets, []*node{unknown(ast.Unparen(assign.Rhs[0]).Pos())}, branch, false)
		}
		if c.block(&ast.BlockStmt{List: cl.Body}, branch) {
			exits = append(exits, branch)
		}
	}
	c.breakExits = c.breakExits[:len(c.breakExits)-1]
	joinExits(env, exits)
	return len(exits) != 0
}

// A closure used only in direct calls can read and write the bindings at each
// call site. Find those calls in select-containing bodies, where a shared
// capture summary would leak writes between mutually exclusive continuations.
// A rebinding, escape or use outside synchronous calls keeps the existing
// conservative callback analysis.
func (c *census) indexSelectCalls(body *ast.BlockStmt) {
	// Count every use, including uses inside escaping functions. Only descend
	// into a named helper once every use is a call from a synchronous body.
	bindings := map[types.Object]*ast.FuncLit{}
	remaining := map[types.Object]int{}
	for n := range ast.Preorder(body) {
		var names, values []ast.Expr
		switch decl := n.(type) {
		case *ast.Ident:
			remaining[c.info.Uses[decl]]++
		case *ast.AssignStmt:
			if decl.Tok == token.DEFINE {
				names, values = decl.Lhs, decl.Rhs
			}
		case *ast.ValueSpec:
			for _, id := range decl.Names {
				names = append(names, id)
			}
			values = decl.Values
		}
		if len(names) == len(values) {
			for i, rhs := range values {
				lit, ok := ast.Unparen(rhs).(*ast.FuncLit)
				id, named := names[i].(*ast.Ident)
				if ok && named && c.info.Defs[id] != nil {
					bindings[c.info.Defs[id]] = lit
				}
			}
		}
	}
	if len(bindings) == 0 {
		return
	}

	hasDefer := map[types.Object]bool{}
	bodies := []*ast.BlockStmt{body}
	for len(bodies) > 0 {
		body := bodies[len(bodies)-1]
		bodies = bodies[:len(bodies)-1]
		ast.Inspect(body, func(n ast.Node) bool {
			var call *ast.CallExpr
			deferred := false
			switch n := n.(type) {
			case *ast.FuncLit, *ast.GoStmt:
				return false
			case *ast.DeferStmt:
				call, deferred = n.Call, true
			case *ast.CallExpr:
				call = n
			default:
				return true
			}
			switch fun := ast.Unparen(call.Fun).(type) {
			case *ast.FuncLit:
				if !deferred {
					bodies = append(bodies, fun.Body)
				}
			case *ast.Ident:
				obj := c.info.Uses[fun]
				lit := bindings[obj]
				if lit == nil {
					return !deferred
				}
				hasDefer[obj] = hasDefer[obj] || deferred
				remaining[obj]--
				if remaining[obj] == 0 {
					c.namedLiterals[obj] = lit
					// Defers still capture their variables. Only synchronous
					// helpers can use the bindings at each call site.
					if !hasDefer[obj] {
						c.inlineLiterals[lit] = true
						bodies = append(bodies, lit.Body)
					}
				}
			}
			return !deferred
		})
	}
}
