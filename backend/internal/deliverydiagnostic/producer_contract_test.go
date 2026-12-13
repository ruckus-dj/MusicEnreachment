package deliverydiagnostic

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Provider-native result codes may be normalized at runtime. Direct string
// literals at the typed producer boundary, however, must be catalog entries.
func TestProducerReasonLiteralsAreCatalogued(t *testing.T) {
	t.Parallel()

	const packageName = "deliverydiagnostic"
	const packagePath = "github.com/ruckus/MusicEnreachment/backend/internal/" + packageName
	root := ".."
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		name := ""
		for _, spec := range file.Imports {
			if spec.Path.Value == strconv.Quote(packagePath) {
				name = packageName
				if spec.Name != nil {
					name = spec.Name.Name
				}
				break
			}
		}
		if name == "" && file.Name.Name != packageName {
			return nil
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch expr := node.(type) {
			case *ast.CompositeLit:
				if !diagnosticSelector(expr.Type, name, "Facts", "Outcome") {
					break
				}
				for _, field := range expr.Elts {
					if pair, ok := field.(*ast.KeyValueExpr); ok {
						if key, ok := pair.Key.(*ast.Ident); ok && key.Name == "Reason" {
							checkDiagnosticReasonLiteral(t, fset, pair.Value)
						}
					}
				}
			case *ast.CallExpr:
				if len(expr.Args) > 0 && diagnosticSelector(expr.Fun, name, "NewOutcome") {
					checkDiagnosticReasonLiteral(t, fset, expr.Args[0])
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func diagnosticSelector(expr ast.Expr, qualifier string, names ...string) bool {
	if qualifier == "" || qualifier == "." {
		ident, ok := expr.(*ast.Ident)
		return ok && matchesDiagnosticName(ident.Name, names)
	}
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	return ok && ident.Name == qualifier && matchesDiagnosticName(selector.Sel.Name, names)
}

func matchesDiagnosticName(name string, names []string) bool {
	for _, expected := range names {
		if name == expected {
			return true
		}
	}
	return false
}

func checkDiagnosticReasonLiteral(t *testing.T, fset *token.FileSet, expr ast.Expr) {
	t.Helper()
	literal, ok := expr.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return
	}
	reason, err := strconv.Unquote(literal.Value)
	if err != nil {
		t.Fatal(err)
	}
	pos := fset.Position(literal.Pos())
	if reason == "acknowledged" && filepath.Base(pos.Filename) == "delivery_diagnostics.go" {
		return // Internal control outcome; never persisted as a failure reason.
	}
	if !KnownReason(reason) {
		t.Errorf("%s: %q is not a catalogued delivery reason", pos, reason)
	}
}
