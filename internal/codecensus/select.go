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
	bindings := map[types.Object]*ast.FuncLit{}
	calls := map[*ast.Ident]bool{}
	immediate := map[*ast.FuncLit]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		var names, values []ast.Expr
		switch decl := n.(type) {
		case *ast.AssignStmt:
			if decl.Tok == token.DEFINE {
				names, values = decl.Lhs, decl.Rhs
			}
		case *ast.ValueSpec:
			for _, id := range decl.Names {
				names = append(names, id)
			}
			values = decl.Values
		case *ast.FuncLit:
			return immediate[decl]
		case *ast.GoStmt, *ast.DeferStmt:
			return false
		case *ast.CallExpr:
			switch fun := ast.Unparen(decl.Fun).(type) {
			case *ast.Ident:
				calls[fun] = true
			case *ast.FuncLit:
				immediate[fun] = true
			}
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
		return true
	})
	if len(bindings) == 0 {
		return
	}
	for n := range ast.Preorder(body) {
		if id, ok := n.(*ast.Ident); ok && !calls[id] {
			delete(bindings, c.info.Uses[id])
		}
	}
	for id := range calls {
		if lit := bindings[c.info.Uses[id]]; lit != nil {
			c.directLiterals[id] = lit
			c.directLiterals[lit] = lit
		}
	}
}
