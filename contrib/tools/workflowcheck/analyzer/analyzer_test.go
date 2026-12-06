package analyzer_test

import (
	"path/filepath"
	"testing"

	"go.temporal.io/sdk/contrib/tools/workflowcheck/analyzer"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	if err := analysis.Validate([]*analysis.Analyzer{analyzer.Analyzer}); err != nil {
		t.Fatal(err)
	}
	if analyzer.Analyzer.Name != "workflowcheck" {
		t.Fatalf("got analyzer name %q, want workflowcheck", analyzer.Analyzer.Name)
	}
	// The workflow package tests the checker. This only checks that the
	// exported analyzer reports the same findings.
	testdata, err := filepath.Abs("../workflow/testdata")
	if err != nil {
		t.Fatal(err)
	}
	analysistest.Run(t, testdata, analyzer.Analyzer, "a")
}
