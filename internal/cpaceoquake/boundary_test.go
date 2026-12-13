package cpaceoquake

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestDraftPackagesDoNotImportFSend enforces the one-way dependency: the
// draft primitives may depend on each other, but never on the fsend
// protocol or CLI. Test files are exempt; production files are not.
func TestDraftPackagesDoNotImportFSend(t *testing.T) {
	const prefix = "github.com/polius/fsend/"
	allowed := map[string]bool{
		prefix + "internal/cpaceoquake": true,
		prefix + "internal/kemeleon":    true,
		prefix + "internal/mlbuaskem":   true,
		prefix + "internal/oquake":      true,
		prefix + "internal/pake":        true,
		prefix + "internal/pqkdf":       true,
	}
	dirs := []string{"pake", "pqkdf", "kemeleon", "mlbuaskem", "oquake", "cpaceoquake"}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		path := filepath.Join("..", dir)
		entries, err := os.ReadDir(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			file := filepath.Join(path, name)
			f, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
			for _, imp := range f.Imports {
				importPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("%s: bad import %s: %v", file, imp.Path.Value, err)
				}
				if strings.HasPrefix(importPath, prefix) && !allowed[importPath] {
					t.Errorf("%s imports %s; draft packages must not depend on fsend", file, importPath)
				}
			}
		}
	}
}
