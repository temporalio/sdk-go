package analyzer_test

import (
	"testing"

	"go.temporal.io/sdk/contrib/tools/workflowcheck/analyzer"
	"golang.org/x/tools/go/analysis"
)

func TestAnalyzer(t *testing.T) {
	if err := analysis.Validate([]*analysis.Analyzer{analyzer.Analyzer}); err != nil {
		t.Fatal(err)
	}
	if analyzer.Analyzer.Name != "workflowcheck" {
		t.Fatalf("got analyzer name %q, want workflowcheck", analyzer.Analyzer.Name)
	}
}
