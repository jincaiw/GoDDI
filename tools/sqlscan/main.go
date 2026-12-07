//go:build ignore

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

func scan(root string) {
	fset := token.NewFileSet()
	n := 0
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil
		}
		n++
		ast.Inspect(f, func(node ast.Node) bool {
			var cond ast.Expr
			var body *ast.BlockStmt
			switch st := node.(type) {
			case *ast.ForStmt:
				cond, body = st.Cond, st.Body
			case *ast.RangeStmt:
				cond, body = st.X, st.Body
			default:
				return true
			}
			call, ok := cond.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Next" {
				return true
			}
			ast.Inspect(body, func(inner ast.Node) bool {
				c, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				s, ok := c.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if s.Sel.Name == "Query" || s.Sel.Name == "QueryRow" || s.Sel.Name == "Exec" {
					fmt.Printf("%s:%d: %s inside a for-rows loop\n", path, fset.Position(c.Pos()).Line, s.Sel.Name)
				}
				return true
			})
			return true
		})
		return nil
	})
	fmt.Fprintf(os.Stderr, "scanned %d files under %s\n", n, root)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: sqlscan <dir> [dir...]")
		os.Exit(2)
	}
	for _, dir := range os.Args[1:] {
		scan(dir)
	}
}
