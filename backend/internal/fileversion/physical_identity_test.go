package fileversion

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionFileOperationsDoNotUsePhysicalIdentity(t *testing.T) {
	t.Parallel()

	// Parse all production Go files, including inactive platform branches.
	// Tests may still compare native IDs to observe whether a rename or link
	// happened; those observations are not inputs to a product decision.
	banned := map[string]bool{
		"SameFile": true, "DirectoryIdentity": true, "DirectoryIdentifier": true,
		"StagedFileWitness": true, "ReadStagedFileWitness": true, "RecordFileWitness": true,
		"RemoveRegisteredWitness": true, "RootHint": true, "ParentHint": true, "StagingHint": true,
		"Dev": true, "Ino": true, "Btim": true, "Btime": true, "STATX_BTIME": true,
		"VolumeSerialNumber": true, "FileIndexHigh": true, "FileIndexLow": true,
	}
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, walkErr error) error {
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
		ast.Inspect(file, func(node ast.Node) bool {
			if ident, ok := node.(*ast.Ident); ok && banned[ident.Name] {
				t.Errorf("%s: physical file identity %q is not an allowed input", fset.Position(ident.Pos()), ident.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
