package layers

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const modulePath = "github.com/ashtonian/gitstead"

// sourceFile is one parsed non-test Go file of the module.
type sourceFile struct {
	path    string // from the module's root, with slashes
	syntax  *ast.File
	fset    *token.FileSet
	imports map[string]string // the name a package has in the file, to its import path
}

// dir is the file's package, as the layer table names it: "." for main,
// else "internal/<name>".
func (f *sourceFile) dir() string {
	dir := path.Dir(f.path)
	return dir
}

func (f *sourceFile) line(node ast.Node) int {
	position := f.fset.Position(node.Pos())
	return position.Line
}

// packageOf returns the import path expr names, or "" when it is not a
// package: a variable, a field or a call's result. The parser resolves what
// the file declares, so a variable that shadows a package is told apart.
func (f *sourceFile) packageOf(expr ast.Expr) string {
	ident, ok := expr.(*ast.Ident)
	if !ok || ident.Obj != nil {
		return ""
	}
	return f.imports[ident.Name]
}

// moduleSource parses every non-test Go file of the module, whatever
// platform it builds for. Nested modules (e2e) are not part of it.
func moduleSource(t *testing.T) []*sourceFile {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []*sourceFile
	walk := func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			err = enterDir(root, name)
			return err
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		file, err := parseSource(filepath.ToSlash(relative), source)
		if err != nil {
			return err
		}
		files = append(files, file)
		return nil
	}
	err := filepath.WalkDir(root, walk)
	if err != nil {
		t.Fatalf("reading the module's source: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("found no Go files")
	}
	return files
}

// enterDir skips what the go command does: hidden and underscored
// directories, testdata, and modules nested in this one.
func enterDir(root, dir string) error {
	if dir == root {
		return nil
	}
	base := filepath.Base(dir)
	if base == "testdata" || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
		return filepath.SkipDir
	}
	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	if err == nil {
		return filepath.SkipDir
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func parseSource(name string, source []byte) (*sourceFile, error) {
	fset := token.NewFileSet()
	syntax, err := parser.ParseFile(fset, name, source, 0)
	if err != nil {
		return nil, err
	}
	imports := map[string]string{}
	for _, spec := range syntax.Imports {
		importPath := importPathOf(spec)
		local := path.Base(importPath)
		if spec.Name != nil {
			local = spec.Name.Name
		}
		imports[local] = importPath
	}
	file := &sourceFile{path: name, syntax: syntax, fset: fset, imports: imports}
	return file, nil
}

// importPathOf unquotes a spec's path, which the parser has already checked.
func importPathOf(spec *ast.ImportSpec) string {
	importPath, _ := strconv.Unquote(spec.Path.Value)
	return importPath
}

// inModule returns the package a gitstead import path names, as the layer
// table names it, and whether it is one.
func inModule(importPath string) (string, bool) {
	pkg, ours := strings.CutPrefix(importPath, modulePath+"/")
	return pkg, ours
}
