// Package handleflow holds the control-flow question that lostrelease and
// spanend both ask: from the statement that binds a handle variable, is
// there a path to a return along which the handle is never used? Which calls
// count as acquisitions, which result of them is the handle, and which
// mentions discharge the obligation are each analyzer's policy — what is
// shared here is the walk.
package handleflow

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/cfg"
)

// Acquisition is one statement that binds a handle variable, the error
// variable bound beside it if the acquiring call returns one, and the
// analyzer's description of the acquiring call for diagnostics.
type Acquisition struct {
	Stmt   ast.Node
	ErrVar *types.Var
	What   string
}

// Find looks for a path through g from the block containing acq.Stmt to a
// return along which v is never mentioned, ignoring the branch taken when
// the acquisition's own error result is non-nil. A mention inside a
// nonReleasing method call — a method that uses the handle without
// discharging it — does not count, nor does the right side of a blank
// assignment; every other mention does, since responsibility may have moved
// with the handle. It returns the return statement it reached, or nil.
func Find(pass *analysis.Pass, g *cfg.CFG, v *types.Var, acq Acquisition, sig *types.Signature, nonReleasing map[string]bool) *ast.ReturnStmt {
	namedResult := false

	for r := range sig.Results().Variables() {
		if r == v {
			namedResult = true
		}
	}

	uses := func(nodes []ast.Node) bool {
		found := false
		// Idents that mention v without discharging it: the receiver of a
		// non-releasing method, or the right side of a blank assignment.
		ignored := map[*ast.Ident]bool{}

		for _, node := range nodes {
			ast.Inspect(node, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && nonReleasing[sel.Sel.Name] {
						if id, ok := ast.Unparen(sel.X).(*ast.Ident); ok && pass.TypesInfo.Uses[id] == v {
							ignored[id] = true
						}
					}
				case *ast.AssignStmt:
					if IsBlankAssign(n) {
						for _, rhs := range n.Rhs {
							if id, ok := ast.Unparen(rhs).(*ast.Ident); ok && pass.TypesInfo.Uses[id] == v {
								ignored[id] = true
							}
						}
					}
				case *ast.Ident:
					if pass.TypesInfo.Uses[n] == v && !ignored[n] {
						found = true
					}
				case *ast.ReturnStmt:
					if n.Results == nil && namedResult {
						found = true
					}
				}

				return !found
			})
		}

		return found
	}

	var (
		defblock *cfg.Block
		rest     []ast.Node
	)

outer:
	for _, b := range g.Blocks {
		for i, n := range b.Nodes {
			if n == acq.Stmt {
				defblock = b
				rest = b.Nodes[i+1:]

				break outer
			}
		}
	}

	if defblock == nil {
		return nil
	}

	if uses(rest) {
		return nil
	}

	if ret := defblock.Return(); ret != nil {
		return ret
	}

	seen := map[*cfg.Block]bool{defblock: true}
	memo := map[*cfg.Block]bool{}

	var search func(b *cfg.Block) *ast.ReturnStmt

	search = func(b *cfg.Block) *ast.ReturnStmt {
		for _, succ := range successors(pass, b, acq.ErrVar) {
			if succ == nil || seen[succ] {
				continue
			}

			seen[succ] = true

			used, ok := memo[succ]
			if !ok {
				used = uses(succ.Nodes)
				memo[succ] = used
			}

			if used {
				continue
			}

			if ret := succ.Return(); ret != nil {
				return ret
			}

			if ret := search(succ); ret != nil {
				return ret
			}
		}

		return nil
	}

	return search(defblock)
}

// IsBlankAssign reports whether every left-hand side of n is the blank
// identifier.
func IsBlankAssign(n *ast.AssignStmt) bool {
	for _, lhs := range n.Lhs {
		if id, ok := lhs.(*ast.Ident); !ok || id.Name != "_" {
			return false
		}
	}

	return true
}

// VarOf resolves id to the variable it defines or uses, or nil.
func VarOf(info *types.Info, id *ast.Ident) *types.Var {
	if v, ok := info.Defs[id].(*types.Var); ok {
		return v
	}

	if v, ok := info.Uses[id].(*types.Var); ok {
		return v
	}

	return nil
}

// successors returns b's successors minus the edges a path cannot take:
// the failure branch of a test on errVar, where the acquisition returned no
// handle and there is nothing to release; and the zero-iteration exit of a
// loop that provably runs at least once, so a use inside such a loop counts
// on every path through it.
func successors(pass *analysis.Pass, b *cfg.Block, errVar *types.Var) []*cfg.Block {
	if len(b.Succs) != 2 {
		return b.Succs
	}

	switch b.Kind {
	case cfg.KindForLoop, cfg.KindRangeLoop:
		// Succs[0] enters the body, Succs[1] leaves the loop.
		if runsAtLeastOnce(pass.TypesInfo, b.Stmt) {
			return []*cfg.Block{b.Succs[0], nil}
		}

		return b.Succs
	}

	if errVar == nil || len(b.Nodes) == 0 {
		return b.Succs
	}

	cond, ok := b.Nodes[len(b.Nodes)-1].(ast.Expr)
	if !ok {
		return b.Succs
	}

	switch failsWhen(pass.TypesInfo, cond, errVar) {
	case token.NEQ: // err != nil: true branch is the failure
		return []*cfg.Block{nil, b.Succs[1]}
	case token.EQL: // err == nil: false branch is the failure
		return []*cfg.Block{b.Succs[0], nil}
	}

	return b.Succs
}

// runsAtLeastOnce reports whether a loop statement's body is certain to
// execute: `for {}`, `for i := c1; i < c2; ...` with constants c1 < c2, a
// range over a positive integer constant, a non-empty composite literal, a
// string constant, or an array type of positive length.
func runsAtLeastOnce(info *types.Info, stmt ast.Stmt) bool {
	switch loop := stmt.(type) {
	case *ast.ForStmt:
		if loop.Cond == nil {
			return true
		}

		return firstIterationHolds(info, loop.Init, loop.Cond)
	case *ast.RangeStmt:
		x := ast.Unparen(loop.X)
		if tv, ok := info.Types[x]; ok && tv.Value != nil {
			switch tv.Value.Kind() {
			case constant.Int:
				n, exact := constant.Int64Val(tv.Value)
				return exact && n > 0
			case constant.String:
				return len(constant.StringVal(tv.Value)) > 0
			}
		}

		if lit, ok := x.(*ast.CompositeLit); ok {
			return len(lit.Elts) > 0
		}

		if tv, ok := info.Types[x]; ok {
			if arr, ok := types.Unalias(tv.Type).Underlying().(*types.Array); ok {
				return arr.Len() > 0
			}
		}
	}

	return false
}

// firstIterationHolds evaluates `i op c` for the pattern `i := c0; i op c`
// where c0 and c are integer constants and i is the loop's own variable.
func firstIterationHolds(info *types.Info, init ast.Stmt, cond ast.Expr) bool {
	assign, ok := init.(*ast.AssignStmt)
	if !ok || assign.Tok != token.DEFINE || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}

	loopVar, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		return false
	}

	start := constInt(info, assign.Rhs[0])

	bin, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok {
		return false
	}

	id, ok := ast.Unparen(bin.X).(*ast.Ident)
	if !ok || info.Uses[id] != info.Defs[loopVar] || start == nil {
		return false
	}

	bound := constInt(info, bin.Y)
	if bound == nil {
		return false
	}

	return constant.Compare(start, bin.Op, bound)
}

// IsBool reports whether v has a boolean type, the shape of a Try form's
// second result.
func IsBool(v *types.Var) bool {
	basic, ok := types.Unalias(v.Type()).Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Bool
}

func constInt(info *types.Info, e ast.Expr) constant.Value {
	tv, ok := info.Types[ast.Unparen(e)]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Int {
		return nil
	}

	return tv.Value
}

// failsWhen reports token.NEQ if the true branch of cond is the failure
// (`err != nil`, `!ok`), token.EQL if the false branch is (`err == nil`,
// `ok`), and token.ILLEGAL if cond does not test the second result.
func failsWhen(info *types.Info, cond ast.Expr, errVar *types.Var) token.Token {
	cond = ast.Unparen(cond)
	if IsBool(errVar) {
		if id, ok := cond.(*ast.Ident); ok && info.Uses[id] == errVar {
			return token.EQL // `if ok`: false branch fails
		}

		if not, ok := cond.(*ast.UnaryExpr); ok && not.Op == token.NOT {
			if id, ok := ast.Unparen(not.X).(*ast.Ident); ok && info.Uses[id] == errVar {
				return token.NEQ // `if !ok`: true branch fails
			}
		}

		return token.ILLEGAL
	}

	bin, ok := cond.(*ast.BinaryExpr)
	if !ok || (bin.Op != token.NEQ && bin.Op != token.EQL) {
		return token.ILLEGAL
	}

	isErr := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		return ok && info.Uses[id] == errVar
	}

	isNil := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return false
		}

		_, ok = info.Uses[id].(*types.Nil)

		return ok
	}
	if (isErr(bin.X) && isNil(bin.Y)) || (isNil(bin.X) && isErr(bin.Y)) {
		return bin.Op
	}

	return token.ILLEGAL
}
