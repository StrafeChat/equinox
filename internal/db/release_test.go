package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// A query released twice goes back into gocql's pool twice: Release resets it whenever its
// count reaches zero, and the second release resets it again while another request may
// already have taken it from the pool - wiping or swapping that request's statement and
// values. Under load that panicked the gateway (a one-value lookup routed with another
// statement's key position) and could hand a request someone else's row. The usual way in
// was `defer q.Release()` plus q.GetRelease / SelectRelease / ExecRelease, which release
// as well; this keeps it from coming back.
func TestNoQueryReleasedTwice(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "tmp", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				return true
			}
			deferred := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if d, ok := n.(*ast.DeferStmt); ok {
					if sel, ok := d.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Release" {
						if id, ok := sel.X.(*ast.Ident); ok {
							deferred[id.Name] = true
						}
					}
				}
				return true
			})
			if len(deferred) == 0 {
				return true
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "GetRelease", "SelectRelease", "ExecRelease":
				default:
					return true
				}
				if v := rootIdent(sel.X); v != "" && deferred[v] {
					t.Errorf("%s: %s releases %s again after `defer %s.Release()`; use %s instead", fset.Position(call.Pos()), sel.Sel.Name, v, v, strings.TrimSuffix(sel.Sel.Name, "Release"))
				}
				return true
			})
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// rootIdent is the variable a chain of calls starts from: q in q.Bind(x).GetRelease.
func rootIdent(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.CallExpr:
			e = x.Fun
		case *ast.SelectorExpr:
			e = x.X
		default:
			return ""
		}
	}
}
