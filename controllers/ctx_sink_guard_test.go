package controllers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var plainRowSinks = map[string]bool{"Query": true, "ShowTable": true, "ExecuteScripts": true}

// The two single-row credential lookups in auth.go cannot return more than
// one row, so they stay on the non-ctx sink.
var plainSinkAllowList = map[string]bool{
	"auth.go:basicPasswordCheckLegacy": true,
	"auth.go:basicPasswordCheckBcrypt": true,
}

func receiverEndsInExecutor(x ast.Expr) bool {
	switch v := x.(type) {
	case *ast.Ident:
		return v.Name == "executor"
	case *ast.SelectorExpr:
		return v.Sel.Name == "executor"
	}
	return false
}

func checkCtxSinkGuard(filename string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	base := filepath.Base(filename)
	var problems []string
	report := func(pos token.Pos, msg string) {
		problems = append(problems, base+":"+strconv.Itoa(fset.Position(pos).Line)+": "+msg)
	}

	for _, imp := range file.Imports {
		if strings.Trim(imp.Path.Value, `"`) == "golang.org/x/sync/errgroup" {
			report(imp.Pos(), "imports errgroup")
		}
	}

	for _, decl := range file.Decls {
		name := "package scope"
		if fn, ok := decl.(*ast.FuncDecl); ok {
			name = fn.Name.Name
		}
		enclosing := base + ":" + name
		ast.Inspect(decl, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.GoStmt:
				report(node.Pos(), "go statement in "+name)
			case *ast.SelectorExpr:
				if pkg, ok := node.X.(*ast.Ident); ok && pkg.Name == "sync" && node.Sel.Name == "WaitGroup" {
					report(node.Pos(), "sync.WaitGroup in "+name)
				}
			case *ast.CallExpr:
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok || !plainRowSinks[sel.Sel.Name] || !receiverEndsInExecutor(sel.X) {
					return true
				}
				if !plainSinkAllowList[enclosing] {
					report(node.Pos(), "non-ctx row sink "+sel.Sel.Name+" in "+name)
				}
			}
			return true
		})
	}
	return problems, nil
}

func TestControllersUseCtxRowSinks(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var scanned []string
	for _, name := range files {
		if !strings.HasSuffix(name, "_test.go") {
			scanned = append(scanned, name)
		}
	}
	sort.Strings(scanned)
	require.NotEmpty(t, scanned, "the guard must scan controller sources")

	var problems []string
	for _, name := range scanned {
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		found, err := checkCtxSinkGuard(name, src)
		require.NoError(t, err)
		problems = append(problems, found...)
	}
	require.Empty(t, problems, "controllers must reach row sinks through ctx methods, sequentially")

	t.Run("flags each banned construct in synthetic sources", func(t *testing.T) {
		t.Parallel()

		banned := map[string]string{
			"query on executor field":   "package x\nfunc (h *H) f() { h.executor.Query(\"q\") }",
			"query on executor var":     "package x\nfunc f(executor E) { executor.Query(\"q\") }",
			"show table on executor":    "package x\nfunc (h *H) f() { h.executor.ShowTable(\"s\", \"t\") }",
			"execute scripts":           "package x\nfunc (h *H) f() { h.executor.ExecuteScripts(\"m\", \"q\", nil) }",
			"go statement":              "package x\nfunc f() { go func() {}() }",
			"errgroup import":           "package x\nimport \"golang.org/x/sync/errgroup\"\nvar _ errgroup.Group",
			"sync waitgroup":            "package x\nimport \"sync\"\nfunc f() { var wg sync.WaitGroup; _ = wg }",
			"auth lookup outside allow": "package x\nfunc (h *H) other() { h.executor.Query(\"q\") }",
		}
		for name, src := range banned {
			problems, err := checkCtxSinkGuard("x.go", []byte(src))
			require.NoError(t, err, name)
			require.NotEmpty(t, problems, name)
		}
	})

	t.Run("accepts ctx sinks and the auth allow-list", func(t *testing.T) {
		t.Parallel()

		clean, err := checkCtxSinkGuard("x.go", []byte("package x\nfunc (h *H) f() { h.executor.QueryCtx(ctx, \"q\"); h.other.Query(\"q\") }"))
		require.NoError(t, err)
		require.Empty(t, clean)

		allowed, err := checkCtxSinkGuard("auth.go", []byte("package x\nfunc (h *H) basicPasswordCheckBcrypt() { h.executor.Query(\"q\") }"))
		require.NoError(t, err)
		require.Empty(t, allowed)

		_, err = checkCtxSinkGuard("x.go", []byte("package x\nfunc ("))
		require.Error(t, err)
	})
}
