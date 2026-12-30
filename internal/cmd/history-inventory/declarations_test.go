package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const declarationFixtureSource = `package example
const defaultRecipe = "example:default"
const customRecipe = "example:custom"
type Fixture struct{}
func TestOriginalRunner(t *T) { suite.Run(t, new(Fixture)) }
func (s *Fixture) exportHistory(recipes ...string) { declareHistoryCorpus(s.T(), defaultRecipe, recipes...) }
func (s *Fixture) TestRenamed() { s.exportHistory(); runOriginalWorkflow() }
func (s *Fixture) TestCustom() { s.exportHistory(customRecipe); runOtherWorkflow() }
func (s *Fixture) TestUndeclared() { text := "s.exportHistory()"; _ = text }
`

func declarationFixture(t *testing.T, source string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "test"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "test", "fixture_test.go"), []byte(source), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Inventory Test", "-c", "user.email=inventory@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Declarations"}} {
		command := exec.Command("git", args...)
		command.Dir = root
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	return root
}

func TestDeclarationDiscoveryUsesActualMethodsAndRecipes(t *testing.T) {
	root := declarationFixture(t, declarationFixtureSource)
	declarations, err := discoverDeclarations(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(declarations) != 2 || declarations[0].ID != "TestOriginalRunner/TestCustom" ||
		declarations[0].Recipe != "example:custom" || declarations[1].ID != "TestOriginalRunner/TestRenamed" ||
		declarations[1].Recipe != "example:default" {
		t.Fatalf("unexpected declarations: %+v", declarations)
	}
	changed := strings.ReplaceAll(declarationFixtureSource, "TestRenamed", "TestChanged")
	if err := os.WriteFile(filepath.Join(root, "test", "fixture_test.go"), []byte(changed), 0644); err != nil {
		t.Fatal(err)
	}
	working, err := discoverDeclarations(root, "")
	if err != nil || working[0].Method != "TestChanged" {
		t.Fatalf("renamed method not derived from source: %+v %v", working, err)
	}
	committed, err := discoverDeclarations(root, "HEAD")
	if err != nil || committed[1].Method != "TestRenamed" {
		t.Fatalf("committed discovery read working edits: %+v %v", committed, err)
	}
	standaloneSource := declarationFixtureSource +
		"\nfunc TestStandalone(t *T) { exportHistory(t, customRecipe); runOriginalWorkflow() }\n"
	standalone, err := discoverDeclarations(declarationFixture(t, standaloneSource), "")
	if err != nil || len(standalone) != 3 ||
		standalone[2].ID != "TestStandalone" || standalone[2].Runner != "TestStandalone" ||
		standalone[2].Receiver != "" || standalone[2].Recipe != "example:custom" {
		t.Fatalf("original standalone declaration not reconstructed: %+v %v", standalone, err)
	}
	sharedSource := strings.Replace(declarationFixtureSource,
		"declareHistoryCorpus(s.T(), defaultRecipe, recipes...)",
		"declareSharedHistoryCorpus(s.T(), s.observer, defaultRecipe, recipes...)", 1)
	shared, err := discoverDeclarations(declarationFixture(t, sharedSource), "")
	if err != nil || len(shared) != 2 || shared[1].Recipe != "example:default" {
		t.Fatalf("shared declaration helper lost the original default recipe: %+v %v", shared, err)
	}
}

func TestDeclarationDiscoveryRejectsLateOrUnresolvedRecipes(t *testing.T) {
	for name, source := range map[string]string{
		"late":              strings.Replace(declarationFixtureSource, "s.exportHistory();", "setup(); s.exportHistory();", 1),
		"unknown-recipe":    strings.Replace(declarationFixtureSource, "s.exportHistory(customRecipe)", "s.exportHistory(missingRecipe)", 1),
		"standalone-recipe": declarationFixtureSource + "\nfunc TestStandalone(t *T) { exportHistory(t) }\n",
		"standalone-subtests": declarationFixtureSource +
			"\nfunc TestStandalone(t *T) { exportHistory(t, customRecipe); t.Run(\"variant\", func(t *T) {}) }\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := discoverDeclarations(declarationFixture(t, source), "")
			if err == nil {
				t.Fatal("expected fail-closed declaration discovery")
			}
		})
	}
}
