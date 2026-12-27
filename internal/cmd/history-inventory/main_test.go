package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDiscoverySeparatesScheduleActionsFromSharedBootstrap(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.test/inventory\n\ngo 1.26.0\n",
		"test/history_corpus_registry_test.go": `package example
const exampleFactory = "example.test/inventory/test:originalFactory"
var historyCorpusSuiteTests = map[string]string{
 "TestScopedRunner/TestOwned": exampleFactory,
}
`,
		"test/scoped_test.go": `package example
type ScopedSuite struct{}
func TestScopedRunner(t *T) { suite.Run(t, new(ScopedSuite)) }
func (s *ScopedSuite) TestOwned() { c.ExecuteWorkflow(ctx, opts, OriginalWorkflow) }
func (s *ScopedSuite) TestUnowned() { c.ExecuteWorkflow(ctx, opts, OtherWorkflow) }
`,
		"example_test.go": `package example
type Base struct{}
type MySuite struct{ Base }
func TestSuite(t *T) { suite.Run(t, new(MySuite)) }
func (s *Base) SetupSuite() { c.ExecuteWorkflow(ctx, opts, Bootstrap) }
func (s *MySuite) helper() { c.ExecuteWorkflow(ctx, opts, OriginalWorkflow) }
func (s *MySuite) TestHelper() { s.helper() }
func (s *MySuite) TestTrigger() { handle.Trigger(ctx, opts) }
func (s *MySuite) TestBackfill() { handle.Backfill(ctx, opts) }
func (s *MySuite) TestBackfillCreate() { c.Create(ctx, Options{ScheduleBackfill: []Backfill{{}}}) }
func (s *MySuite) TestMetadataOnly() { c.Create(ctx, Options{Spec: Spec{}}) }
type VariableSuite struct{}
func TestVariableRunner(t *T) {
 s := new(VariableSuite)
 suite.Run(t, s)
}
func (s *VariableSuite) TestVariableOwned() { c.ExecuteWorkflow(ctx, opts, OriginalWorkflow) }
func ExamplePure() { println("example") }
func ExampleOutput() {
 println("example")
 // Output: example
}
func FuzzPure(f *F) { f.Add("seed") }
func BenchmarkPure(b *B) { for b.Loop() {} }
func (s *MySuite) TestVariants() {
 for _, tc := range []struct{name string; value int}{{"first", 1}, {name: "second", value: 2}} {
  s.Run(tc.name, func() { s.helper() })
 }
}
`,
	}
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Inventory Test", "-c", "user.email=inventory@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Fixture"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	output := filepath.Join(root, "inventory.json")
	if err := run(root, output); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var discovered inventory
	if err := json.Unmarshal(data, &discovered); err != nil {
		t.Fatal(err)
	}
	tests := map[string]test{}
	for _, row := range discovered.Tests {
		tests[row.Symbol] = row
	}
	for _, name := range []string{"TestHelper", "TestTrigger", "TestBackfill", "TestBackfillCreate"} {
		if len(tests[name].StartEvidence) == 0 {
			t.Errorf("%s: missing action/helper start evidence", name)
		}
	}
	owned := tests["TestOwned"]
	if owned.Disposition != "export-opt-in" || owned.Factory != "example.test/inventory/test:originalFactory" || owned.Runner != "TestScopedRunner" {
		t.Errorf("explicit suite factory/ownership path not resolved: %+v", owned)
	}
	if tests["TestUnowned"].Disposition != "history-start-review-required" {
		t.Errorf("unregistered suite method was implicitly opted in: %+v", tests["TestUnowned"])
	}
	if tests["TestVariableOwned"].Runner != "TestVariableRunner" {
		t.Errorf("local suite variable lost its original runner: %+v", tests["TestVariableOwned"])
	}
	for name, kind := range map[string]string{"ExamplePure": "example", "ExampleOutput": "example", "FuzzPure": "fuzz", "BenchmarkPure": "benchmark"} {
		if tests[name].Kind != kind || tests[name].BodySHA256 == "" {
			t.Errorf("additional Go declaration omitted from complete census: %+v", tests[name])
		}
	}
	if !tests["ExamplePure"].ExampleRecognized || tests["ExamplePure"].ExampleHasOutput ||
		!tests["ExampleOutput"].ExampleHasOutput {
		t.Errorf("Go example runnability was guessed rather than read from output directives: %+v %+v",
			tests["ExamplePure"], tests["ExampleOutput"])
	}
	metadata := tests["TestMetadataOnly"]
	if len(metadata.StartEvidence) != 0 || len(metadata.SharedFixtureStarts) != 1 {
		t.Errorf("metadata-only test was conflated with bootstrap: %+v", metadata)
	}
	var names []string
	for _, v := range tests["TestVariants"].Variants {
		if v.Kind == "literal-table-name" {
			names = append(names, v.Name)
		}
	}
	if len(names) != 2 || names[0] != "first" || names[1] != "second" {
		t.Fatalf("named table variants missing: %v", names)
	}
	if err := os.WriteFile(filepath.Join(root, "example_test.go"),
		[]byte("package example\nfunc TestWorkingEdit(t *T) { c.ExecuteWorkflow(ctx, opts, Modified) }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "untracked_test.go"),
		[]byte("package example\nfunc TestUntracked(t *T) { c.ExecuteWorkflow(ctx, opts, Untracked) }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runRevision(root, output, "HEAD"); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var committed inventory
	if err := json.Unmarshal(data, &committed); err != nil {
		t.Fatal(err)
	}
	foundOriginal := false
	for _, row := range committed.Tests {
		if row.Symbol == "TestWorkingEdit" || row.Symbol == "TestUntracked" {
			t.Errorf("working-tree source leaked into committed inventory: %s", row.Symbol)
		}
		foundOriginal = foundOriginal || row.Symbol == "TestHelper"
	}
	if !foundOriginal || len(committed.ParseErrors) != 0 {
		t.Fatalf("committed source inventory lost original declarations: %+v", committed)
	}
}
