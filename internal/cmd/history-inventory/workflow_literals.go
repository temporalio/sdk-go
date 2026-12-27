package main

import (
	"go/ast"
	"go/token"
	"go/types"
)

type workflowLiteralBinding struct {
	Registration   ref    `json:"registration"`
	Implementation ref    `json:"implementation"`
	Expression     string `json:"registration_expression"`
	Binding        string `json:"binding"`
	Scope          string `json:"scope,omitempty"`
}

func workflowLiteralBindings(fset *token.FileSet, path string, fd *ast.FuncDecl, bindings environmentBindings) []workflowLiteralBinding {
	modified := map[types.Object]bool{}
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && bindings.object(id) != nil &&
					bindings.declarations[bindings.object(id)] != n {
					modified[bindings.object(id)] = true
				}
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				if id, ok := n.X.(*ast.Ident); ok && bindings.object(id) != nil {
					modified[bindings.object(id)] = true
				}
			}
		}
		return true
	})
	var result []workflowLiteralBinding
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		name, _ := called(call.Fun)
		if name != "RegisterWorkflow" && name != "RegisterWorkflowWithOptions" && name != "RegisterDynamicWorkflow" {
			return true
		}
		implementation := call.Args[0]
		literal, _ := implementation.(*ast.FuncLit)
		if id, ok := implementation.(*ast.Ident); ok {
			if modified[bindings.object(id)] {
				return true
			}
			switch declaration := bindings.declarations[bindings.object(id)].(type) {
			case *ast.AssignStmt:
				if len(declaration.Lhs) == 1 && len(declaration.Rhs) == 1 {
					literal, _ = declaration.Rhs[0].(*ast.FuncLit)
				}
			case *ast.ValueSpec:
				if len(declaration.Names) == 1 && len(declaration.Values) == 1 {
					literal, _ = declaration.Values[0].(*ast.FuncLit)
				}
			}
		}
		if literal != nil {
			result = append(result, workflowLiteralBinding{
				Registration:   ref{path, fset.Position(call.Pos()).Line},
				Implementation: ref{path, fset.Position(literal.Pos()).Line},
				Expression:     text(fset, call.Fun),
				Binding:        text(fset, implementation),
			})
		}
		return true
	})
	return result
}
