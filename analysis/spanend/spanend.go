// Package spanend defines an Analyzer that reports xray spans that are
// started but not ended on every path.
//
// # Analyzer spanend
//
// spanend: check that spans started with xray.Tracer.Start are ended
//
// A span that never reaches End is never recorded — its duration lands in no
// sink, its error in no histogram, and a trace assembled downstream has a
// hole where it should be. The way it is lost is the way a release is lost:
// an early return between the start and the deferred end.
//
//	_, sp := tracer.Start(ctx, "op")
//	if err != nil {
//	    return err // <- spanend: this path never ends the span
//	}
//	defer sp.End()
//
// The check covers every call to (*xray.Tracer).Start whose second result is
// bound to a named variable. Dropping it entirely — `_, _ = tracer.Start…`,
// the fire-and-forget shape the package documents as fine — is not reported,
// and neither is a span whose responsibility visibly moves: any mention of
// the variable other than Context, SetError, and AddAttrs counts, because
// passing the span to a helper may be its ending. End itself, a defer, a
// store, a return of the span — all discharge. Context, SetError, and
// AddAttrs use the span without ending it, so a path whose only mention is
// one of those is still reported.
//
// The methods are nil-safe on a disabled tracer's nil *Span, and End is
// idempotent, so no path can end a span twice; the only failure this check
// looks for is the path that never ends it at all.
package spanend

import (
	"fmt"
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/cfg"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/apsis-io/velocity/analysis/internal/handleflow"
)

var Analyzer = &analysis.Analyzer{
	Name:     "spanend",
	Doc:      "check that spans started with xray.Tracer.Start are ended on all paths",
	URL:      "https://pkg.go.dev/github.com/apsis-io/velocity/analysis/spanend",
	Run:      run,
	Requires: []*analysis.Analyzer{inspect.Analyzer, ctrlflow.Analyzer},
}

const xrayPath = "github.com/apsis-io/velocity/xray"

// nonEnding are *Span methods that use the span without ending it. Every
// other mention of a span variable counts as a use, since responsibility may
// have moved with it — End, a defer, passing the span to a helper, storing or
// returning it.
var nonEnding = map[string]bool{
	"Context":  true,
	"SetError": true,
	"AddAttrs": true,
}

func run(pass *analysis.Pass) (any, error) {
	if !importsXray(pass.Pkg) {
		return nil, nil
	}

	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	insp.Preorder([]ast.Node{(*ast.FuncLit)(nil), (*ast.FuncDecl)(nil)}, func(n ast.Node) {
		runFunc(pass, n)
	})

	return nil, nil
}

// importsXray reports whether pkg imports the xray package, so a repository
// that never touches xray pays nothing for the walk.
func importsXray(pkg *types.Package) bool {
	for _, imp := range pkg.Imports() {
		if imp.Path() == xrayPath {
			return true
		}
	}

	return false
}

func runFunc(pass *analysis.Pass, node ast.Node) {
	var funcScope *types.Scope

	switch v := node.(type) {
	case *ast.FuncLit:
		funcScope = pass.TypesInfo.Scopes[v.Type]
	case *ast.FuncDecl:
		funcScope = pass.TypesInfo.Scopes[v.Type]
	}

	handles := make(map[*types.Var]handleflow.Acquisition)

	ast.PreorderStack(node, nil, func(n ast.Node, stack []ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok && len(stack) > 0 {
			return false // nested functions are analyzed on their own
		}

		call, ok := n.(*ast.CallExpr)
		if !ok || !isSpanStart(pass, call) || len(stack) == 0 {
			return true
		}

		// The span is the second name bound by the enclosing statement: the
		// first is the context Start hands back.
		//
		//	_, sp := tracer.Start(ctx, "op")
		var names []*ast.Ident

		stmt := stack[len(stack)-1]
		switch stmt := stmt.(type) {
		case *ast.ValueSpec:
			names = stmt.Names
		case *ast.AssignStmt:
			for _, lhs := range stmt.Lhs {
				id, _ := lhs.(*ast.Ident)
				names = append(names, id)
			}
		default:
			return true
		}

		if len(names) < 2 || names[1] == nil || names[1].Name == "_" {
			return true // dropped span: the fire-and-forget shape is fine
		}

		v := handleflow.VarOf(pass.TypesInfo, names[1])
		if v == nil || !funcScope.Contains(v.Pos()) {
			return true // defined outside this function: assume other uses
		}

		handles[v] = handleflow.Acquisition{Stmt: stmt, What: "xray.Tracer.Start"}

		return true
	})

	if len(handles) == 0 {
		return
	}

	cfgs := pass.ResultOf[ctrlflow.Analyzer].(*ctrlflow.CFGs)

	var (
		g   *cfg.CFG
		sig *types.Signature
	)

	switch node := node.(type) {
	case *ast.FuncDecl:
		sig, _ = pass.TypesInfo.Defs[node.Name].Type().(*types.Signature)
		g = cfgs.FuncDecl(node)
	case *ast.FuncLit:
		sig, _ = pass.TypesInfo.Types[node.Type].Type.(*types.Signature)
		g = cfgs.FuncLit(node)
	}

	if sig == nil || g == nil {
		return
	}

	for v, acq := range handles {
		ret := handleflow.Find(pass, g, v, acq, sig, nonEnding)
		if ret == nil {
			continue
		}

		line := pass.Fset.Position(acq.Stmt.Pos()).Line
		pass.ReportRangef(acq.Stmt, "span returned by %s is not ended on all paths", acq.What)

		pos, end := ret.Pos(), ret.End()
		if pass.Fset.File(pos) != pass.Fset.File(end) {
			end = pos // synthetic return at the closing brace
		}

		pass.Report(analysis.Diagnostic{
			Pos:     pos,
			End:     end,
			Message: fmt.Sprintf("this return statement may be reached without ending the span started on line %d", line),
		})
	}
}

// isSpanStart reports whether call is (*xray.Tracer).Start from the xray
// package.
func isSpanStart(pass *analysis.Pass, call *ast.CallExpr) bool {
	fn, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != xrayPath || fn.Name() != "Start" {
		return false
	}

	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}

	t := types.Unalias(recv.Type())
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}

	named, ok := t.(*types.Named)

	return ok && named.Obj().Name() == "Tracer"
}
