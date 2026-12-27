package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestEnvironmentBindingsRejectReassignmentAndShadowedClients(t *testing.T) {
	source := `package fixture
func TestBindings() {
 env := s.NewTestWorkflowEnvironment()
 env.ExecuteWorkflow(original)
 {
  env := dialClient()
  env.ExecuteWorkflow(ctx, options, original)
 }
 func() { env.ExecuteWorkflow(original) }()
 changed := s.NewTestWorkflowEnvironment()
 changed = dialClient()
 changed.ExecuteWorkflow(ctx, options, original)
 escaped := s.NewTestWorkflowEnvironment()
 replace(&escaped)
 escaped.ExecuteWorkflow(ctx, options, original)
 opaque := anotherFactory()
 opaque.ExecuteWorkflow(ctx, options, original)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	result := environmentStarts(fset, "fixture.go", file.Decls[0].(*ast.FuncDecl))
	if len(result) != 2 || result[0].Start.Line != 4 || result[1].Start.Line != 9 {
		t.Fatalf("expected only the original binding and its closure use, got %+v", result)
	}
	for _, row := range result {
		if row.Binding != "env" || row.Constructor.Line != 3 || row.Expression != "s.NewTestWorkflowEnvironment()" {
			t.Errorf("wrong constructor provenance: %+v", row)
		}
	}
}
