package main

import (
	"go/ast"
	"go/token"
)

type environmentStart struct {
	Start       ref    `json:"start"`
	Constructor ref    `json:"constructor"`
	Expression  string `json:"constructor_expression"`
	Binding     string `json:"binding"`
}

// Lexical bindings distinguish local environments from same-named clients and
// shadowed variables. Constructor API ownership still requires fixture evidence.
func environmentStarts(fset *token.FileSet, path string, fd *ast.FuncDecl) []environmentStart {
	origins := map[*ast.Object]*ast.CallExpr{}
	invalid := map[*ast.Object]bool{}
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assignment.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Obj == nil {
				continue
			}
			if assignment.Tok != token.DEFINE || id.Obj.Decl != assignment {
				invalid[id.Obj] = true
				continue
			}
			if len(assignment.Lhs) == 1 && len(assignment.Rhs) == 1 {
				constructor, ok := assignment.Rhs[0].(*ast.CallExpr)
				if ok {
					name, _ := called(constructor.Fun)
					if name == "NewTestWorkflowEnvironment" {
						origins[id.Obj] = constructor
					}
				}
			}
		}
		return true
	})
	// Taking the binding's address permits reassignment through an alias.
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		if unary, ok := node.(*ast.UnaryExpr); ok && unary.Op == token.AND {
			if id, ok := unary.X.(*ast.Ident); ok && id.Obj != nil {
				invalid[id.Obj] = true
			}
		}
		return true
	})
	var result []environmentStart
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		ce, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := ce.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "ExecuteWorkflow" {
			return true
		}
		id, ok := selector.X.(*ast.Ident)
		if !ok || id.Obj == nil || invalid[id.Obj] {
			return true
		}
		constructor := origins[id.Obj]
		if constructor != nil && constructor.Pos() < ce.Pos() {
			result = append(result, environmentStart{
				Start:       ref{path, fset.Position(ce.Pos()).Line},
				Constructor: ref{path, fset.Position(constructor.Pos()).Line},
				Expression:  text(fset, constructor), Binding: id.Name,
			})
		}
		return true
	})
	return result
}
