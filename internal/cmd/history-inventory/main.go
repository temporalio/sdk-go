// history-inventory reports syntactic test/start provenance without executing workflows.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/doc"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type ref struct {
	File string `json:"file"`
	Line int    `json:"line"`
}

type call struct {
	ref
	Name       string   `json:"name"`
	Expression string   `json:"expression"`
	Arguments  []string `json:"arguments,omitempty"`
	Scope      string   `json:"scope,omitempty"`
	receiver   string
}

type variant struct {
	ref
	Kind       string `json:"kind"`
	Name       string `json:"name,omitempty"`
	Expression string `json:"expression,omitempty"`
}

type function struct {
	ref
	key, pkg, name, receiver, binding string
	calls                             []call
	variants                          []variant
	literals                          []ref
	environments                      []environmentStart
	bodySHA256                        string
	signature                         string
	goVersion                         string
	exampleRecognized                 bool
	exampleHasOutput                  bool
	workflowLiterals                  []workflowLiteralBinding
	firstStatement                    string
}

type test struct {
	ref
	ID                      string                   `json:"id"`
	Module                  string                   `json:"module"`
	Package                 string                   `json:"package"`
	Receiver                string                   `json:"receiver,omitempty"`
	Symbol                  string                   `json:"symbol"`
	Runner                  string                   `json:"runner,omitempty"`
	Variants                []variant                `json:"variants,omitempty"`
	StartEvidence           []call                   `json:"start_evidence,omitempty"`
	EnvironmentBindings     []environmentStart       `json:"local_environment_bindings,omitempty"`
	SharedFixtureStarts     []call                   `json:"shared_fixture_starts,omitempty"`
	FixtureEvidence         []call                   `json:"fixture_evidence,omitempty"`
	Registrations           []call                   `json:"workflow_registrations,omitempty"`
	Helpers                 []string                 `json:"reachable_local_helpers,omitempty"`
	Unresolved              []call                   `json:"unresolved_helper_calls,omitempty"`
	WorkflowLiterals        []ref                    `json:"reachable_function_literals,omitempty"`
	Disposition             string                   `json:"disposition"`
	Reason                  string                   `json:"reason"`
	Factory                 string                   `json:"factory,omitempty"`
	DiscoveryLimits         []string                 `json:"discovery_limits,omitempty"`
	BodySHA256              string                   `json:"body_sha256"`
	Signature               string                   `json:"signature"`
	GoVersion               string                   `json:"source_go_version,omitempty"`
	DirectCalls             []call                   `json:"direct_calls,omitempty"`
	Imports                 map[string]string        `json:"imports,omitempty"`
	Kind                    string                   `json:"kind"`
	ExampleRecognized       bool                     `json:"example_recognized,omitempty"`
	ExampleHasOutput        bool                     `json:"example_has_output,omitempty"`
	WorkflowLiteralBindings []workflowLiteralBinding `json:"workflow_literal_bindings,omitempty"`
	FirstStatement          string                   `json:"first_statement,omitempty"`
}

type inventory struct {
	SchemaVersion  int      `json:"schema_version"`
	SourceRevision string   `json:"source_revision"`
	Commands       []string `json:"discovery_commands"`
	Modules        []string `json:"modules"`
	Tests          []test   `json:"tests"`
	ParseErrors    []string `json:"parse_errors,omitempty"`
	Limits         []string `json:"limits"`
}

var startNames = map[string]bool{
	"ExecuteWorkflow": true, "StartWorkflowExecution": true,
	"SignalWithStartWorkflow": true, "SignalWithStartWorkflowExecution": true,
	"NewWithStartWorkflowOperation": true, "UpdateWithStartWorkflow": true,
	"ExecuteMultiOperation": true, "ResetWorkflowExecution": true,
	"StartWorkflow": true, "StartUntypedWorkflow": true, "StartUpdateWithStartWorkflow": true,
	"Trigger": true, "Backfill": true,
}

func main() {
	rootFlag := flag.String("root", ".", "SDK repository root")
	output := flag.String("output", "", "JSON output path; stdout when empty")
	declarations := flag.Bool("declarations", false, "List first-statement exportHistory declarations only")
	revision := flag.String("revision", "", "Committed source revision to inspect; working tree when empty")
	flag.Parse()
	root, err := filepath.Abs(*rootFlag)
	if err == nil && *declarations {
		var result []exportDeclaration
		result, err = discoverDeclarations(root, *revision)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(result)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err == nil {
		err = runRevision(root, *output, *revision)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func git(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	return cmd.Output()
}

func text(fset *token.FileSet, node ast.Node) string {
	var b bytes.Buffer
	if node != nil {
		_ = format.Node(&b, fset, node)
	}
	return b.String()
}

func receiverName(expr ast.Expr) string {
	switch n := expr.(type) {
	case *ast.Ident:
		return n.Name
	case *ast.StarExpr:
		return receiverName(n.X)
	case *ast.SelectorExpr:
		return receiverName(n.X) + "." + n.Sel.Name
	case *ast.IndexExpr:
		return receiverName(n.X)
	case *ast.IndexListExpr:
		return receiverName(n.X)
	}
	return ""
}

func called(expr ast.Expr) (name, receiver string) {
	switch n := expr.(type) {
	case *ast.Ident:
		return n.Name, ""
	case *ast.SelectorExpr:
		return n.Sel.Name, receiverName(n.X)
	case *ast.IndexExpr:
		return called(n.X)
	case *ast.IndexListExpr:
		return called(n.X)
	}
	return "", ""
}

func fixtureName(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "newtestworkflowenvironment") ||
		strings.Contains(lower, "newtestactivityenvironment") ||
		strings.Contains(lower, "timeskipping") || strings.Contains(lower, "startdevserver") ||
		strings.Contains(lower, "newmock") || name == "Dial" || name == "NewClient" ||
		strings.Contains(lower, "newclient") || strings.Contains(lower, "startworker") ||
		name == "RegisterWorkflowWithOptions" || name == "NewWorkflowReplayerWithOptions" ||
		name == "RegisterDynamicWorkflow"
}

func registrationName(name string) bool {
	return name == "RegisterWorkflow" || name == "RegisterWorkflowWithOptions" || name == "RegisterDynamicWorkflow"
}

func assertionName(name string) bool {
	return name == "T" || name == "Run" || name == "Require" || name == "Assert" ||
		name == "Equal" || name == "EqualValues" || name == "NoError" || name == "Error" ||
		name == "True" || name == "False" || name == "Nil" || name == "NotNil" ||
		name == "Eventually" || name == "Log" || name == "Logf" || name == "Helper"
}

func tableVariants(fset *token.FileSet, path string, lit *ast.CompositeLit) []variant {
	array, ok := lit.Type.(*ast.ArrayType)
	if !ok {
		return nil
	}
	st, ok := array.Elt.(*ast.StructType)
	if !ok {
		return nil
	}
	names := map[int]string{}
	index := 0
	for _, field := range st.Fields.List {
		for _, name := range field.Names {
			if name.Name == "name" || name.Name == "Name" || name.Name == "testName" || name.Name == "scenario" {
				names[index] = name.Name
			}
			index++
		}
	}
	var variants []variant
	for _, elt := range lit.Elts {
		row, ok := elt.(*ast.CompositeLit)
		if !ok {
			continue
		}
		for i, value := range row.Elts {
			field := names[i]
			if kv, ok := value.(*ast.KeyValueExpr); ok {
				field = text(fset, kv.Key)
				value = kv.Value
			}
			if field != "name" && field != "Name" && field != "testName" && field != "scenario" {
				continue
			}
			if value, ok := value.(*ast.BasicLit); ok && value.Kind == token.STRING {
				name, _ := strconv.Unquote(value.Value)
				variants = append(variants, variant{
					ref:  ref{path, fset.Position(value.Pos()).Line},
					Kind: "literal-table-name", Name: name,
					Expression: field,
				})
			}
		}
	}
	return variants
}

func run(root, output string) error {
	return runRevision(root, output, "")
}

func runRevision(root, output, sourceRevision string) error {
	committed := sourceRevision != ""
	reference := "HEAD"
	if committed {
		reference = sourceRevision
	}
	revision, err := git(root, "rev-parse", "--verify", reference+"^{commit}")
	if err != nil {
		return err
	}
	sourceRevision = strings.TrimSpace(string(revision))
	listCommand := []string{"ls-files", "--cached", "--others", "--exclude-standard", "-z"}
	if committed {
		listCommand = []string{"ls-tree", "-rz", "--name-only", sourceRevision}
	}
	files, err := git(root, listCommand...)
	if err != nil {
		return err
	}
	readSource := func(path string) ([]byte, error) {
		if committed {
			return git(root, "show", sourceRevision+":"+path)
		}
		return os.ReadFile(filepath.Join(root, path))
	}
	result := inventory{
		SchemaVersion: 1, SourceRevision: strings.TrimSpace(string(revision)),
		Commands: []string{
			"git " + strings.Join(listCommand, " "),
		},
		Limits: []string{
			"Go AST discovery, not a workflow interpreter or proof of runtime reachability.",
			"Local named helper calls and embedded suite methods are followed; external/dynamic receivers remain explicit.",
			"Named table candidates and Run expressions are syntax evidence, not invented runtime parameter combinations.",
			"testdata/vendor/hidden fixture declarations are listed but not counted as runnable test packages.",
			"An unresolved row is not an approved exclusion; each requires the stated factory/lifecycle review.",
		},
	}
	var paths []string
	moduleDirs := map[string]string{}
	for _, path := range strings.Split(string(files), "\x00") {
		if filepath.Base(path) == "go.mod" {
			b, readErr := readSource(path)
			if readErr != nil {
				return readErr
			}
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "module ") {
					moduleDirs[filepath.ToSlash(filepath.Dir(path))] = strings.TrimSpace(strings.TrimPrefix(line, "module "))
					result.Modules = append(result.Modules, path)
					break
				}
			}
		}
		if strings.HasSuffix(path, ".go") {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	sort.Strings(result.Modules)
	fset := token.NewFileSet()
	functions := map[string]*function{}
	byName := map[string][]*function{}
	embeds := map[string][]string{}
	runners := map[string]string{}
	opted := map[string]bool{}
	suiteOpted := map[string]string{}
	constants := map[string]string{}
	declarationsByID := map[string]exportDeclaration{}
	declarationRevision := ""
	if committed {
		declarationRevision = sourceRevision
	}
	declarations, declarationErr := discoverDeclarations(root, declarationRevision)
	if declarationErr != nil {
		result.ParseErrors = append(result.ParseErrors, declarationErr.Error())
	}
	for _, declaration := range declarations {
		declarationsByID[declaration.ID] = declaration
	}
	imports := map[string]map[string]string{}
	importPackages := map[string]string{}
	for _, path := range paths {
		source, readErr := readSource(path)
		if readErr != nil {
			return readErr
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(root, path), source, 0)
		if parseErr != nil {
			result.ParseErrors = append(result.ParseErrors, path+": "+parseErr.Error())
			continue
		}
		pkg := filepath.ToSlash(filepath.Dir(path)) + ":" + file.Name.Name
		environmentBindings := bindEnvironments(fset, file)
		examples := map[string]*doc.Example{}
		if strings.Contains(string(source), "func Example") {
			commented, commentErr := parser.ParseFile(token.NewFileSet(), path, source, parser.ParseComments)
			if commentErr == nil {
				for _, example := range doc.Examples(commented) {
					examples["Example"+example.Name] = example
				}
			}
		}
		imports[path] = map[string]string{}
		for _, spec := range file.Imports {
			importPath, _ := strconv.Unquote(spec.Path.Value)
			alias := filepath.Base(importPath)
			if spec.Name != nil {
				alias = spec.Name.Name
			}
			imports[path][alias] = importPath
		}
		for d := filepath.ToSlash(filepath.Dir(path)); ; d = filepath.ToSlash(filepath.Dir(d)) {
			if module, ok := moduleDirs[d]; ok {
				relative, relErr := filepath.Rel(d, filepath.Dir(path))
				if relErr != nil {
					return relErr
				}
				importPath := module
				if relative != "." {
					importPath += "/" + filepath.ToSlash(relative)
				}
				if !strings.HasSuffix(file.Name.Name, "_test") {
					importPackages[importPath] = pkg
				}
				break
			}
			if d == "." {
				break
			}
		}
		for _, decl := range file.Decls {
			if gen, ok := decl.(*ast.GenDecl); ok {
				for _, spec := range gen.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						if st, ok := ts.Type.(*ast.StructType); ok {
							for _, field := range st.Fields.List {
								if len(field.Names) == 0 {
									embeds[pkg+":"+ts.Name.Name] = append(embeds[pkg+":"+ts.Name.Name], receiverName(field.Type))
								}
							}
						}
					}
					if value, ok := spec.(*ast.ValueSpec); ok {
						if gen.Tok == token.CONST {
							for i, name := range value.Names {
								if i < len(value.Values) {
									if literal, ok := value.Values[i].(*ast.BasicLit); ok && literal.Kind == token.STRING {
										constants[pkg+":"+name.Name], _ = strconv.Unquote(literal.Value)
									}
								}
							}
						}
						for i, name := range value.Names {
							if path == "test/history_corpus_test.go" && name.Name == "historyCorpusTests" && i < len(value.Values) {
								if lit, ok := value.Values[i].(*ast.CompositeLit); ok {
									for _, elt := range lit.Elts {
										if kv, ok := elt.(*ast.KeyValueExpr); ok && text(fset, kv.Value) == "true" {
											if key, ok := kv.Key.(*ast.BasicLit); ok {
												name, _ := strconv.Unquote(key.Value)
												opted[name] = true
											}
										}
									}
								}
							}
							if path == "test/history_corpus_registry_test.go" && name.Name == "historyCorpusSuiteTests" && i < len(value.Values) {
								if lit, ok := value.Values[i].(*ast.CompositeLit); ok {
									for _, elt := range lit.Elts {
										if kv, ok := elt.(*ast.KeyValueExpr); ok {
											if key, ok := kv.Key.(*ast.BasicLit); ok {
												path, _ := strconv.Unquote(key.Value)
												suiteOpted[path] = pkg + ":" + text(fset, kv.Value)
											}
										}
									}
								}
							}
						}
					}
				}
			}
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			f := &function{ref: ref{path, fset.Position(fd.Pos()).Line}, pkg: pkg, name: fd.Name.Name}
			if fd.Recv != nil {
				f.receiver = receiverName(fd.Recv.List[0].Type)
				if len(fd.Recv.List[0].Names) > 0 {
					f.binding = fd.Recv.List[0].Names[0].Name
				}
			}
			f.key = pkg + ":" + f.receiver + "." + f.name
			f.signature = text(fset, fd.Type)
			if len(fd.Body.List) > 0 {
				f.firstStatement = text(fset, fd.Body.List[0])
			}
			f.goVersion = file.GoVersion
			if example := examples[f.name]; example != nil {
				f.exampleRecognized = true
				f.exampleHasOutput = example.Output != "" || example.EmptyOutput
			}
			bodyHash := sha256.Sum256([]byte(text(fset, fd.Body)))
			f.bodySHA256 = hex.EncodeToString(bodyHash[:])
			f.environments = environmentStarts(fset, path, fd, environmentBindings)
			f.workflowLiterals = workflowLiteralBindings(fset, path, fd, environmentBindings)
			ast.Inspect(fd.Body, func(node ast.Node) bool {
				if lit, ok := node.(*ast.CompositeLit); ok {
					f.variants = append(f.variants, tableVariants(fset, path, lit)...)
				}
				if kv, ok := node.(*ast.KeyValueExpr); ok {
					key, ok := kv.Key.(*ast.Ident)
					if ok && (key.Name == "ScheduleBackfill" || key.Name == "TriggerImmediately") {
						f.calls = append(f.calls, call{
							ref:  ref{path, fset.Position(kv.Pos()).Line},
							Name: "schedule-action-config", Expression: text(fset, kv),
						})
					}
				}
				if lit, ok := node.(*ast.FuncLit); ok {
					f.literals = append(f.literals, ref{path, fset.Position(lit.Pos()).Line})
				}
				ce, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				name, recv := called(ce.Fun)
				c := call{ref: ref{path, fset.Position(ce.Pos()).Line}, Name: name, receiver: recv, Expression: text(fset, ce.Fun)}
				for _, arg := range ce.Args {
					c.Arguments = append(c.Arguments, text(fset, arg))
				}
				f.calls = append(f.calls, c)
				if name == "Run" && len(ce.Args) > 0 {
					v := variant{ref: c.ref, Kind: "Run", Expression: text(fset, ce.Args[0])}
					if lit, ok := ce.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v.Name, _ = strconv.Unquote(lit.Value)
					}
					f.variants = append(f.variants, v)
					if recv == "suite" && len(ce.Args) > 1 {
						var suiteType string
						switch n := ce.Args[1].(type) {
						case *ast.CallExpr:
							if len(n.Args) == 1 && receiverName(n.Fun) == "new" {
								suiteType = receiverName(n.Args[0])
							}
						case *ast.UnaryExpr:
							if cl, ok := n.X.(*ast.CompositeLit); ok {
								suiteType = receiverName(cl.Type)
							}
						case *ast.Ident:
							suiteType = receiverName(environmentBindings.bindingType(n))
						}
						if suiteType != "" {
							runners[pkg+":"+suiteType] = f.name
						}
					}
				}
				return true
			})
			functions[f.key] = f
			byName[pkg+":"+f.name] = append(byName[pkg+":"+f.name], f)
		}
	}
	resolve := func(f *function, c call) []*function {
		candidates := byName[f.pkg+":"+c.Name]
		var found []*function
		if c.receiver == "" {
			for _, candidate := range candidates {
				if candidate.receiver == "" {
					found = append(found, candidate)
				}
			}
		} else if c.receiver == f.binding && f.receiver != "" {
			types := []string{f.receiver}
			seen := map[string]bool{}
			for len(types) > 0 {
				t := types[0]
				types = types[1:]
				if seen[t] {
					continue
				}
				seen[t] = true
				types = append(types, embeds[f.pkg+":"+t]...)
			}
			for _, candidate := range candidates {
				if seen[candidate.receiver] {
					found = append(found, candidate)
				}
			}
		} else if path := imports[f.File][c.receiver]; strings.Contains(path, "test") {
			for _, candidate := range byName[importPackages[path]+":"+c.Name] {
				if candidate.receiver == "" {
					found = append(found, candidate)
				}
			}
		}
		return found
	}
	var keys []string
	for key := range functions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		f := functions[key]
		if !strings.HasSuffix(f.File, "_test.go") {
			continue
		}
		kind := ""
		for _, prefix := range []string{"Test", "Example", "Fuzz", "Benchmark"} {
			if strings.HasPrefix(f.name, prefix) {
				kind = strings.ToLower(prefix)
				break
			}
		}
		if kind == "" {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(f.File))
		var module string
		var moduleDir string
		for d := dir; ; d = filepath.ToSlash(filepath.Dir(d)) {
			if value, ok := moduleDirs[d]; ok {
				module = value
				moduleDir = d
				break
			}
			if d == "." {
				break
			}
		}
		t := test{
			ref: f.ref, Module: module, Package: f.pkg, Receiver: f.receiver, Symbol: f.name,
			EnvironmentBindings: f.environments, BodySHA256: f.bodySHA256,
			Signature: f.signature, GoVersion: f.goVersion, DirectCalls: f.calls,
			Imports:           imports[f.File],
			Kind:              kind,
			ExampleRecognized: f.exampleRecognized, ExampleHasOutput: f.exampleHasOutput,
			FirstStatement: f.firstStatement,
		}
		t.ID = f.pkg + "::" + f.receiver + "." + f.name
		if f.receiver == "" {
			t.Runner = f.name
		} else {
			t.Runner = runners[f.pkg+":"+f.receiver]
		}
		if t.Runner != "" {
			t.ID = t.Runner
			if f.receiver != "" {
				t.ID += "/" + f.name
			}
			relative, relErr := filepath.Rel(moduleDir, dir)
			if relErr != nil {
				return relErr
			}
			importPath := module
			if relative != "." {
				importPath += "/" + filepath.ToSlash(relative)
			}
			t.ID = importPath + "::" + t.ID
		}
		type visit struct {
			function *function
			scope    string
		}
		queue := []visit{{f, "test"}}
		for _, hook := range []string{"SetupSuite", "SetupTest", "BeforeTest", "AfterTest", "TearDownTest", "TearDownSuite"} {
			scope := "test-lifecycle"
			if hook == "SetupSuite" || hook == "TearDownSuite" {
				scope = "shared-suite-lifecycle"
			}
			for _, target := range resolve(f, call{Name: hook, receiver: f.binding}) {
				queue = append(queue, visit{target, scope})
			}
		}
		seen := map[string]bool{}
		for len(queue) > 0 {
			next := queue[0]
			current := next.function
			queue = queue[1:]
			if seen[current.key+":"+next.scope] {
				continue
			}
			seen[current.key+":"+next.scope] = true
			if current != f {
				t.Helpers = append(t.Helpers, current.key)
			}
			t.Variants = append(t.Variants, current.variants...)
			t.WorkflowLiterals = append(t.WorkflowLiterals, current.literals...)
			for _, literal := range current.workflowLiterals {
				literal.Scope = next.scope
				t.WorkflowLiteralBindings = append(t.WorkflowLiteralBindings, literal)
			}
			for _, c := range current.calls {
				c.Scope = next.scope
				if startNames[c.Name] || c.Name == "schedule-action-config" {
					if next.scope == "shared-suite-lifecycle" {
						t.SharedFixtureStarts = append(t.SharedFixtureStarts, c)
					} else {
						t.StartEvidence = append(t.StartEvidence, c)
					}
				}
				if fixtureName(c.Name) {
					t.FixtureEvidence = append(t.FixtureEvidence, c)
				}
				if registrationName(c.Name) {
					t.Registrations = append(t.Registrations, c)
				}
				targets := resolve(current, c)
				for _, target := range targets {
					queue = append(queue, visit{target, next.scope})
				}
				if len(targets) == 0 && !assertionName(c.Name) && (c.receiver == current.binding && current.binding != "" || c.receiver == "" && strings.HasPrefix(c.Name, "test")) {
					t.Unresolved = append(t.Unresolved, c)
				}
			}
		}
		sort.Strings(t.Helpers)
		t.Disposition = "no-resolved-start"
		t.Reason = fmt.Sprintf("%s:%d %s: no client/workflow start resolved in this declaration or its discovered local helpers; not a proof against external/dynamic helper starts", f.File, f.Line, f.name)
		if len(t.Unresolved) > 0 {
			t.Disposition = "unresolved-local-helper"
			t.Reason = fmt.Sprintf("%s:%d %s: unresolved helper %s at %s:%d requires receiver/callback review", f.File, f.Line, f.name, t.Unresolved[0].Expression, t.Unresolved[0].File, t.Unresolved[0].Line)
		}
		if len(t.StartEvidence) > 0 {
			t.Disposition = "history-start-review-required"
			c := t.StartEvidence[0]
			t.Reason = fmt.Sprintf("%s:%d %s reaches %s at %s:%d; original workflow registrations and client/factory lifecycle require an explicit export decision", f.File, f.Line, f.name, c.Expression, c.File, c.Line)
		}
		if f.receiver == "IntegrationTestSuite" && opted[f.name] && dir == "test" {
			t.Disposition = "export-opt-in"
			t.Factory = "go.temporal.io/sdk/test:newHistoryCorpusReplayer"
			t.Reason = fmt.Sprintf("%s:%d %s is explicitly selected by the committed Go factory map; runtime evidence must be joined by source revision/test ID", f.File, f.Line, f.name)
		}
		if factory, ok := suiteOpted[t.Runner+"/"+f.name]; ok && dir == "test" {
			t.Disposition = "export-opt-in"
			t.Factory = constants[factory]
			t.Reason = fmt.Sprintf("%s:%d %s has an explicit suite observer/factory registry entry; capture and replay receipts remain separate evidence", f.File, f.Line, f.name)
			if t.Factory == "" {
				t.Disposition = "unresolved-factory-registration"
				t.Reason += "; factory constant could not be resolved"
			}
		}
		declarationID := t.Runner + "/" + f.name
		if f.receiver == "" {
			declarationID = f.name
		}
		if declaration, ok := declarationsByID[declarationID]; ok && dir == "test" {
			t.Disposition = "export-opt-in"
			t.Factory = declaration.Recipe
			t.Reason = fmt.Sprintf("%s:%d declares exportHistory as its first statement; fixture owns runtime attribution; replay receipts remain separate evidence", declaration.File, declaration.Line)
		}
		if strings.Contains("/"+f.File, "/testdata/") || strings.Contains("/"+f.File, "/vendor/") {
			t.Disposition = "non-runnable-fixture"
			t.Reason = fmt.Sprintf("%s:%d %s is a tracked analyzer/testdata fixture, not a package selected by normal Go test discovery", f.File, f.Line, f.name)
		}
		if f.receiver != "" && t.Runner == "" {
			t.DiscoveryLimits = append(t.DiscoveryLimits, "suite runner not statically bound; ID is the exact package/receiver symbol, not an invented go test path")
		}
		if len(t.StartEvidence) == 0 {
			t.DiscoveryLimits = append(t.DiscoveryLimits, "external helper packages and interface/function-value dispatch can generate histories; unresolved evidence is not an exclusion approval")
		}
		result.Tests = append(result.Tests, t)
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if output == "" {
		_, err = os.Stdout.Write(data)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return err
	}
	return os.WriteFile(output, data, 0644)
}
