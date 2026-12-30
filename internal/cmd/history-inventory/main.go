// history-inventory lists test-local history export declarations.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
)

type ref struct {
	File string `json:"file"`
	Line int    `json:"line"`
}

func main() {
	rootFlag := flag.String("root", ".", "SDK repository root")
	declarations := flag.Bool("declarations", false, "List first-statement exportHistory declarations")
	revision := flag.String("revision", "", "Committed source revision to inspect; working tree when empty")
	flag.Parse()
	if !*declarations || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := listDeclarations(*rootFlag, *revision); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func listDeclarations(rootFlag, revision string) error {
	root, err := filepath.Abs(rootFlag)
	if err != nil {
		return err
	}
	declarations, err := discoverDeclarations(root, revision)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(declarations)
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
