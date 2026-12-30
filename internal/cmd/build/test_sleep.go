package main

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
)

//go:embed test-sleep-exceptions.txt
var testSleepExceptions string

const testSleepExceptionsPath = "internal/cmd/build/test-sleep-exceptions.txt"

func checkTestSleeps(root fs.FS, exceptionsFile string, output io.Writer) error {
	legacy, exceptions, err := parseTestSleepExceptions(exceptionsFile)
	if err != nil {
		return err
	}

	violations := 0
	err = fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != "." && strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			switch entry.Name() {
			case "node_modules", "testdata", "vendor":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}

		source, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		return inspectTestSleeps(path, source, func(pos token.Position, key string) {
			if legacy[key] > 0 {
				legacy[key]--
				return
			}
			if exceptions[key] > 0 {
				exceptions[key]--
				return
			}
			violations++
			fmt.Fprintf(output, "%s: fixed sleep in test. Wait for an observable event or use bounded polling. If the test needs real elapsed time, add this entry with a tab and a reason under [exceptions] in %s:\n  %s\n", pos, testSleepExceptionsPath, key)
		})
	})
	if err != nil {
		return fmt.Errorf("check test sleeps: %w", err)
	}
	if violations > 0 {
		return fmt.Errorf("found %d unapproved fixed sleeps in tests", violations)
	}
	for _, key := range slices.Sorted(maps.Keys(exceptions)) {
		if exceptions[key] > 0 {
			return fmt.Errorf("%s: unused exception for %q", testSleepExceptionsPath, key)
		}
	}
	return nil
}

func parseTestSleepExceptions(exceptionsFile string) (map[string]int, map[string]int, error) {
	legacy := make(map[string]int)
	exceptions := make(map[string]int)
	var section string
	for index, line := range strings.Split(exceptionsFile, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch line {
		case "[legacy]", "[exceptions]":
			section = line
			continue
		}
		switch section {
		case "[legacy]":
			legacy[line]++
		case "[exceptions]":
			key, reason, ok := strings.Cut(line, "\t")
			if !ok || strings.TrimSpace(key) == "" || strings.TrimSpace(reason) == "" {
				return nil, nil, fmt.Errorf("%s:%d: each exception requires a reason separated by a tab", testSleepExceptionsPath, index+1)
			}
			exceptions[strings.TrimSpace(key)]++
		default:
			return nil, nil, fmt.Errorf("%s:%d: expected [legacy] or [exceptions]", testSleepExceptionsPath, index+1)
		}
	}
	return legacy, exceptions, nil
}

func inspectTestSleeps(path string, source []byte, report func(token.Position, string)) error {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, path, source, parser.ParseComments)
	if err != nil {
		return err
	}
	if ast.IsGenerated(file) {
		return nil
	}
	var timePackage, synctestPackage string
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}
		switch importPath {
		case "time":
			timePackage = importName(spec, "time")
		case "testing/synctest":
			synctestPackage = importName(spec, "synctest")
		}
	}
	if timePackage == "" {
		return nil
	}

	for _, decl := range file.Decls {
		scope := "package"
		if fn, ok := decl.(*ast.FuncDecl); ok {
			scope = fn.Name.Name
			if fn.Recv != nil {
				scope = types.ExprString(fn.Recv.List[0].Type) + "." + scope
			}
		}
		selectCases := make(map[ast.Stmt]bool)
		virtualTime := make(map[*ast.FuncLit]bool)
		ast.Inspect(decl, func(node ast.Node) bool {
			var sleep ast.Expr
			switch node := node.(type) {
			case *ast.CommClause:
				selectCases[node.Comm] = true
			case *ast.CallExpr:
				if isImportedFunction(node.Fun, timePackage, "Sleep") {
					sleep = node
				}
				if len(node.Args) == 2 && isImportedFunction(node.Fun, synctestPackage, "Test") {
					if fn, ok := ast.Unparen(node.Args[1]).(*ast.FuncLit); ok {
						virtualTime[fn] = true
					}
				}
			case *ast.FuncLit:
				if virtualTime[node] {
					return false
				}
			case *ast.ExprStmt:
				if selectCases[node] {
					break
				}
				receive, ok := ast.Unparen(node.X).(*ast.UnaryExpr)
				if ok && receive.Op == token.ARROW {
					after, ok := ast.Unparen(receive.X).(*ast.CallExpr)
					if ok && isImportedFunction(after.Fun, timePackage, "After") {
						sleep = node.X
					}
				}
			}
			if sleep != nil {
				pos := files.PositionFor(sleep.Pos(), false)
				report(pos, path+" "+scope+" "+types.ExprString(sleep))
			}
			return true
		})
	}
	return nil
}

func importName(spec *ast.ImportSpec, fallback string) string {
	if spec.Name == nil {
		return fallback
	}
	return spec.Name.Name
}

func isImportedFunction(expr ast.Expr, pkgName, name string) bool {
	expr = ast.Unparen(expr)
	if pkgName == "." {
		id, ok := expr.(*ast.Ident)
		return ok && id.Name == name && id.Obj == nil
	}
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && pkg.Name == pkgName && pkg.Obj == nil
}
