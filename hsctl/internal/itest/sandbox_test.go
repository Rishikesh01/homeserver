package itest_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const itestPath = "github.com/Rishikesh01/homeserver/hsctl/internal/itest"

// TestEveryIntegrationPackageIsGuarded: every package with integration tests imports itest, whose
// init refuses to run them outside the sandbox. A package that doesn't would run on the host.
// This is a plain unit test (no build tag), so `go test ./...` catches a new unguarded package.
func TestEveryIntegrationPackageIsGuarded(t *testing.T) {
	root, err := filepath.Abs("../..") // hsctl/
	if err != nil {
		t.Fatal(err)
	}
	tagged := map[string]bool{}  // dir -> has integration test files
	guarded := map[string]bool{} // dir -> one of them imports itest
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "testdata" || n == "vendor" || (strings.HasPrefix(n, ".") && p != root) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			return err
		}
		integration := false
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:build") && strings.Contains(c.Text, "integration") {
					integration = true
				}
			}
		}
		if !integration {
			return nil
		}
		dir := filepath.Dir(p)
		tagged[dir] = true
		for _, imp := range f.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); path == itestPath {
				guarded[dir] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tagged) == 0 {
		t.Fatal("found no integration test packages: is the walk looking in the right place?")
	}
	for dir := range tagged {
		if !guarded[dir] && !strings.HasSuffix(dir, filepath.Join("internal", "itest")) {
			rel, _ := filepath.Rel(root, dir)
			t.Errorf("%s has integration tests but none of them imports itest, so nothing stops them running on the host: add a sandbox_test.go with `import _ %q`", rel, itestPath)
		}
	}
}
