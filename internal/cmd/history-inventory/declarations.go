package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type exportDeclaration struct {
	ref
	ID               string `json:"id"`
	Receiver         string `json:"receiver"`
	Method           string `json:"method"`
	Runner           string `json:"runner"`
	Recipe           string `json:"recipe"`
	RecipeExpression string `json:"recipe_expression"`
}

func discoverDeclarations(root, revision string) ([]exportDeclaration, error) {
	var paths []byte
	var err error
	if revision == "" {
		paths, err = git(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "test")
	} else {
		paths, err = git(root, "ls-tree", "-rz", "--name-only", revision, "--", "test")
	}
	if err != nil {
		return nil, err
	}
	files := map[string]*ast.File{}
	fset := token.NewFileSet()
	constants, defaults, runners := map[string]string{}, map[string]string{}, map[string]string{}
	for _, path := range strings.Split(string(paths), "\x00") {
		if !strings.HasSuffix(path, "_test.go") {
			continue
		}
		var source []byte
		if revision == "" {
			source, err = os.ReadFile(filepath.Join(root, path))
		} else {
			source, err = git(root, "show", revision+":"+path)
		}
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(fset, path, source, 0)
		if err != nil {
			return nil, fmt.Errorf("parse export declarations in %s: %w", path, err)
		}
		files[path] = file
		pkg := filepath.Dir(path) + ":" + file.Name.Name
		for _, decl := range file.Decls {
			if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.CONST {
				for _, spec := range gen.Specs {
					value := spec.(*ast.ValueSpec)
					for i, name := range value.Names {
						if i < len(value.Values) {
							if literal, ok := value.Values[i].(*ast.BasicLit); ok && literal.Kind == token.STRING {
								constants[pkg+":"+name.Name], _ = strconv.Unquote(literal.Value)
							}
						}
					}
				}
			}
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				name, recv := called(call.Fun)
				if fn.Recv != nil && fn.Name.Name == "exportHistory" {
					recipeIndex := -1
					switch name {
					case "declareHistoryCorpus":
						recipeIndex = 1
					case "declareSharedHistoryCorpus":
						recipeIndex = 2
					}
					if recipeIndex >= 0 && len(call.Args) > recipeIndex {
						defaults[pkg+":"+receiverName(fn.Recv.List[0].Type)] = text(fset, call.Args[recipeIndex])
					}
				}
				if fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && recv == "suite" && name == "Run" && len(call.Args) >= 2 {
					var receiver string
					switch value := call.Args[1].(type) {
					case *ast.CallExpr:
						if id, ok := value.Fun.(*ast.Ident); ok && id.Name == "new" && len(value.Args) == 1 {
							receiver = receiverName(value.Args[0])
						}
					case *ast.UnaryExpr:
						if literal, ok := value.X.(*ast.CompositeLit); ok {
							receiver = receiverName(literal.Type)
						}
					}
					if receiver != "" {
						runners[pkg+":"+receiver] = fn.Name.Name
					}
				}
				return true
			})
		}
	}
	result := []exportDeclaration{}
	for path, file := range files {
		pkg := filepath.Dir(path) + ":" + file.Name.Name
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			var declaration *ast.CallExpr
			standaloneSubtests := false
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if ok {
					name, recv := called(call.Fun)
					if fn.Recv == nil && name == "Run" && fn.Type.Params.NumFields() == 1 &&
						len(fn.Type.Params.List[0].Names) == 1 &&
						recv == fn.Type.Params.List[0].Names[0].Name {
						standaloneSubtests = true
					}
					ownedMethod := fn.Recv != nil && len(fn.Recv.List[0].Names) == 1 &&
						recv == fn.Recv.List[0].Names[0].Name
					if name == "exportHistory" && (ownedMethod || (fn.Recv == nil && recv == "")) {
						declaration = call
					}
				}
				return true
			})
			if declaration == nil {
				continue
			}
			if standaloneSubtests {
				return nil, fmt.Errorf("%s: standalone export with subtests requires a separately reviewed selection group", fn.Name.Name)
			}
			first, ok := fn.Body.List[0].(*ast.ExprStmt)
			if !ok || first.X != declaration {
				return nil, fmt.Errorf("%s:%d: exportHistory must be the test's first statement", path, fset.Position(declaration.Pos()).Line)
			}
			receiver := ""
			arguments := declaration.Args
			if fn.Recv == nil {
				if len(arguments) != 2 || fn.Type.Params.NumFields() != 1 ||
					len(fn.Type.Params.List[0].Names) != 1 ||
					text(fset, arguments[0]) != fn.Type.Params.List[0].Names[0].Name {
					return nil, fmt.Errorf("%s: standalone exportHistory requires its testing.T parameter and an explicit recipe", fn.Name.Name)
				}
				arguments = arguments[1:]
			} else {
				receiver = receiverName(fn.Recv.List[0].Type)
			}
			key := pkg + ":" + receiver
			recipeExpression := defaults[key]
			if len(arguments) == 1 {
				recipeExpression = text(fset, arguments[0])
			} else if len(arguments) > 1 {
				return nil, fmt.Errorf("%s: exportHistory accepts at most one explicit recipe", fn.Name.Name)
			}
			recipe := constants[pkg+":"+recipeExpression]
			if strings.HasPrefix(recipeExpression, `"`) {
				recipe, err = strconv.Unquote(recipeExpression)
				if err != nil {
					return nil, err
				}
			}
			runner := runners[key]
			id := runner + "/" + fn.Name.Name
			if fn.Recv == nil {
				runner, id = fn.Name.Name, fn.Name.Name
			}
			if recipe == "" || runner == "" {
				return nil, fmt.Errorf("%s:%d: unresolved export recipe %q or suite runner for %s", path, fset.Position(fn.Pos()).Line, recipeExpression, receiver)
			}
			result = append(result, exportDeclaration{
				ref: ref{path, fset.Position(declaration.Pos()).Line},
				ID:  id, Receiver: receiver, Method: fn.Name.Name,
				Runner: runner, Recipe: recipe, RecipeExpression: recipeExpression,
			})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}
