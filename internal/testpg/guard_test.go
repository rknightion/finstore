package testpg

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// serverStart matches what a test would need to start a server of its own: every way begins with
// making a cluster, by one of these programs or inside a container or embedded-server library.
var serverStart = regexp.MustCompile(`\b(initdb|pg_ctl|pg_ctlcluster|pg_createcluster|embedded-postgres|testcontainers-go)\b|\bpostgres:\d`)

// serverStarts returns the position of every string in a Go source file that starts a server.
func serverStarts(fset *token.FileSet, file *ast.File) []string {
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if v, err := strconv.Unquote(lit.Value); err == nil && serverStart.MatchString(v) {
			found = append(found, fset.Position(lit.Pos()).String()+": "+lit.Value)
		}
		return true
	})
	return found
}

func TestNoTestStartsAServerOutsideThisPackage(t *testing.T) {
	fset := token.NewFileSet()
	scanned := 0
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != "../.." && (strings.HasPrefix(name, ".") || name == "vendor" || path == "../../internal/testpg") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		scanned++
		for _, at := range serverStarts(fset, file) {
			t.Errorf("%s: start servers through internal/testpg only", at)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 100 {
		t.Fatalf("scanned %d Go files: the guard is not reading the repository", scanned)
	}
}

func TestTheGuardSeesAServerStart(t *testing.T) {
	for src, want := range map[string]int{
		`exec.Command("initdb", "-D", dir)`:                     1,
		`exec.Command("/usr/lib/postgresql/18/bin/pg_ctl")`:     1,
		`run("sh", "-c", "initdb -D x && pg_ctl -D x start")`:   1,
		`exec.Command("docker", "run", "postgres:18")`:          1,
		`runPG(t, "pg_dump", "-d", "postgresql://u@/postgres")`: 0,
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "x_test.go", "package x\nfunc f() { "+src+" }", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := serverStarts(fset, file); len(got) != want {
			t.Errorf("%s: %d starts found (%v), want %d", src, len(got), got, want)
		}
	}
}

func TestOnlyListedTestsMayStartAPrivateServer(t *testing.T) {
	for name, allowed := range map[string]bool{
		"TestServiceEndToEnd":               true,
		"TestServiceEndToEnd/a_subtest":     true,
		"TestNotListed":                     false,
		"TestNotListed/TestServiceEndToEnd": false,
	} {
		if err := checkPrivate("app", name); (err == nil) != allowed {
			t.Errorf("app %s: %v, want allowed %v", name, err, allowed)
		}
	}
	if err := checkPrivate("store", "TestServiceEndToEnd"); err == nil {
		t.Error("a test listed in one package may start a server in another")
	}
	if testPackage != "testpg" {
		t.Errorf("the package under test is %q, want testpg", testPackage)
	}
}

// An entry whose test was renamed or removed would let a later test of that name through.
func TestEveryListedTestExists(t *testing.T) {
	for key, reason := range privateServers {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s has no reason", key)
		}
		pkg, name, _ := strings.Cut(key, "/")
		files, err := filepath.Glob(filepath.Join("..", pkg, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, path := range files {
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("privateServers lists %s, which does not exist", key)
		}
	}
}
