package main

import (
	"go/ast"
	"go/token"
	"go/types"
)

type environmentStart struct {
	Start       ref    `json:"start"`
	Constructor ref    `json:"constructor"`
	Expression  string `json:"constructor_expression"`
	Binding     string `json:"binding"`
	OwnerType   string `json:"constructor_owner_type,omitempty"`
	OwnerImport string `json:"constructor_owner_import,omitempty"`
}

type environmentBindings struct {
	info         types.Info
	declarations map[types.Object]ast.Node
}

func bindEnvironments(fset *token.FileSet, file *ast.File) environmentBindings {
	b := environmentBindings{declarations: map[types.Object]ast.Node{}}
	found := false
	ast.Inspect(file, func(node ast.Node) bool {
		if selector, ok := node.(*ast.SelectorExpr); ok &&
			(selector.Sel.Name == "NewTestWorkflowEnvironment" || selector.Sel.Name == "Run" ||
				selector.Sel.Name == "RegisterWorkflow" || selector.Sel.Name == "RegisterWorkflowWithOptions" ||
				selector.Sel.Name == "RegisterDynamicWorkflow") {
			found = true
		}
		return !found
	})
	if !found {
		return b
	}
	b.info.Defs = map[*ast.Ident]types.Object{}
	b.info.Uses = map[*ast.Ident]types.Object{}
	// Inventory files need not compile independently. Use only compiler-recorded
	// lexical objects; unresolved types/imports do not establish API ownership.
	config := types.Config{Error: func(error) {}}
	_, _ = config.Check(file.Name.Name, fset, []*ast.File{file}, &b.info)
	ast.Inspect(file, func(node ast.Node) bool {
		var names []*ast.Ident
		switch declaration := node.(type) {
		case *ast.AssignStmt:
			for _, lhs := range declaration.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					names = append(names, id)
				}
			}
		case *ast.ValueSpec:
			names = declaration.Names
		case *ast.Field:
			names = declaration.Names
		}
		for _, name := range names {
			if object := b.info.Defs[name]; object != nil {
				b.declarations[object] = node
			}
		}
		return true
	})
	return b
}

func (b environmentBindings) object(id *ast.Ident) types.Object {
	if object := b.info.Defs[id]; object != nil {
		return object
	}
	return b.info.Uses[id]
}

func (b environmentBindings) bindingType(id *ast.Ident) ast.Expr {
	if b.object(id) == nil {
		return nil
	}
	var value ast.Expr
	switch decl := b.declarations[b.object(id)].(type) {
	case *ast.ValueSpec:
		if decl.Type != nil {
			return decl.Type
		}
		if len(decl.Names) == 1 && len(decl.Values) == 1 {
			value = decl.Values[0]
		}
	case *ast.AssignStmt:
		if len(decl.Lhs) == 1 && len(decl.Rhs) == 1 {
			value = decl.Rhs[0]
		}
	case *ast.Field:
		return decl.Type
	}
	if unary, ok := value.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		value = unary.X
	}
	if literal, ok := value.(*ast.CompositeLit); ok {
		return literal.Type
	}
	if call, ok := value.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "new" {
			if _, builtin := b.object(fn).(*types.Builtin); builtin {
				return call.Args[0]
			}
		}
	}
	return nil
}

// Lexical bindings distinguish local environments from same-named clients and
// shadowed variables. Constructor API ownership still requires fixture evidence.
func environmentStarts(fset *token.FileSet, path string, fd *ast.FuncDecl, bindings environmentBindings) []environmentStart {
	origins := map[types.Object]*ast.CallExpr{}
	invalid := map[types.Object]bool{}
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assignment.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || bindings.object(id) == nil {
				continue
			}
			object := bindings.object(id)
			if assignment.Tok != token.DEFINE || bindings.declarations[object] != assignment {
				invalid[object] = true
				continue
			}
			if len(assignment.Lhs) == 1 && len(assignment.Rhs) == 1 {
				constructor, ok := assignment.Rhs[0].(*ast.CallExpr)
				if ok {
					name, _ := called(constructor.Fun)
					if name == "NewTestWorkflowEnvironment" {
						origins[object] = constructor
					}
				}
			}
		}
		return true
	})
	// Taking the binding's address permits reassignment through an alias.
	ast.Inspect(fd.Body, func(node ast.Node) bool {
		if unary, ok := node.(*ast.UnaryExpr); ok && unary.Op == token.AND {
			if id, ok := unary.X.(*ast.Ident); ok && bindings.object(id) != nil {
				invalid[bindings.object(id)] = true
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
		if !ok || bindings.object(id) == nil || invalid[bindings.object(id)] {
			return true
		}
		constructor := origins[bindings.object(id)]
		if constructor != nil && constructor.Pos() < ce.Pos() {
			row := environmentStart{
				Start:       ref{path, fset.Position(ce.Pos()).Line},
				Constructor: ref{path, fset.Position(constructor.Pos()).Line},
				Expression:  text(fset, constructor), Binding: id.Name,
			}
			if selector, ok := constructor.Fun.(*ast.SelectorExpr); ok {
				if owner, ok := selector.X.(*ast.Ident); ok {
					typ := bindings.bindingType(owner)
					row.OwnerType = text(fset, typ)
					if named, ok := typ.(*ast.SelectorExpr); ok {
						if alias, ok := named.X.(*ast.Ident); ok {
							if imported, ok := bindings.object(alias).(*types.PkgName); ok {
								row.OwnerImport = imported.Imported().Path()
							}
						}
					}
				}
			}
			result = append(result, row)
		}
		return true
	})
	return result
}
