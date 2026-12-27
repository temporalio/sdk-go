package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestWorkflowLiteralBindingsDoNotConfuseActivityOrShadowedFunctions(t *testing.T) {
	source := `package fixture
func TestRegistrations() {
 workflowFn := func(ctx Context) error { return nil }
 w.RegisterWorkflow(workflowFn)
 w.RegisterActivity(func() {})
 w.RegisterWorkflowWithOptions(func(ctx Context) error { return nil }, options)
 {
  workflowFn := OriginalNamedWorkflow
  w.RegisterWorkflow(workflowFn)
 }
 changed := func(ctx Context) error { return nil }
 changed = OriginalNamedWorkflow
 w.RegisterWorkflow(changed)
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	rows := workflowLiteralBindings(fset, "fixture.go", file.Decls[0].(*ast.FuncDecl), bindEnvironments(fset, file))
	if len(rows) != 2 || rows[0].Implementation.Line != 3 || rows[0].Registration.Line != 4 ||
		rows[1].Implementation.Line != 6 || rows[1].Registration.Line != 6 {
		t.Fatalf("original workflow implementation bindings were guessed: %+v", rows)
	}
}

func TestWorkflowLiteralBindingsIdentifyOriginalLocalCaptures(t *testing.T) {
	source := `package fixture
func TestCapture() {
 originalEndpoint := "original"
 wf := func(ctx Context) string { return originalEndpoint }
 w.RegisterWorkflow(wf)
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	rows := workflowLiteralBindings(fset, "fixture.go", file.Decls[0].(*ast.FuncDecl), bindEnvironments(fset, file))
	if len(rows) != 1 || len(rows[0].Captures) != 1 ||
		rows[0].Captures[0].Name != "originalEndpoint" || rows[0].Captures[0].Line != 3 {
		t.Fatalf("original local capture provenance missing: %+v", rows)
	}
}
