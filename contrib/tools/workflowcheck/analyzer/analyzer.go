// Package analyzer exports the workflowcheck analyzer as a package-level
// variable, for tools that load analyzers from an exported name, such as
// custom golangci-lint builds and multichecker programs.
package analyzer

import (
	"go.temporal.io/sdk/contrib/tools/workflowcheck/workflow"
	"golang.org/x/tools/go/analysis"
)

// Analyzer is the workflowcheck analyzer with the default configuration. Use
// its flags, such as -config, to change the configuration. Programs that need
// to construct a checker with a custom [workflow.Config] should call
// [workflow.NewChecker] and [workflow.Checker.NewAnalyzer] instead.
//
// Analyzer holds the state of one checker, so a process should run it with one
// configuration.
var Analyzer *analysis.Analyzer = workflow.NewChecker(workflow.Config{}).NewAnalyzer()
