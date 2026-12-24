//go:build !integration && !e2e

package tools_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
)

func TestPublishableModuleInventory(t *testing.T) {
	// Arrange: tracked source is the inventory authority, not ignored build artifacts.
	root := rootDir(t)
	if err := validateIndex(t, root); err != nil {
		t.Fatal(err)
	}
	publish := strings.Fields(mustRun(t, root, nil, "make", "--no-print-directory", "-s", "modules"))
	paths := strings.Split(
		mustRun(
			t,
			root,
			nil,
			"git",
			"ls-files",
			"--cached",
			"--",
			"go.mod",
			"**/go.mod",
		),
		"\n",
	)
	// Act.
	found := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != "" {
			found = append(found, filepath.ToSlash(filepath.Dir(path)))
		}
	}
	wantPublish := found
	// Assert.
	slices.Sort(wantPublish)
	slices.Sort(publish)
	if !slices.Equal(publish, wantPublish) {
		t.Fatalf("publishable inventory: listed %v; expected %v", publish, wantPublish)
	}
}

func TestGoWorkspaceIsolated(t *testing.T) {
	// Arrange: an ambient workspace must not decide module resolution for tooling.
	t.Setenv("GOWORK", "/nonexistent/ambient.go.work")
	// Act.
	actual := mustRun(t, t.TempDir(), []string{"GOENV=off"}, "go", "env", "GOWORK")
	// Assert.
	if actual != "off" {
		t.Fatalf("ambient workspace leaked: %s", actual)
	}
}

func TestModulePathsMatchDirectories(t *testing.T) {
	// Arrange.
	root := rootDir(t)
	dirs := strings.Fields(mustRun(t, root, nil, "make", "-s", "modules"))
	rootManifest, err := modfile.Parse("go.mod", read(t, filepath.Join(root, "go.mod")), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Act / Assert.
	for _, dir := range dirs {
		manifest, err := modfile.Parse("go.mod", read(t, filepath.Join(root, dir, "go.mod")), nil)
		if err != nil {
			t.Fatal(err)
		}
		want := rootManifest.Module.Mod.Path
		if dir != "." {
			want += "/" + dir
		}
		if manifest.Module.Mod.Path != want {
			t.Fatalf("module %s: got %s, want %s", dir, manifest.Module.Mod.Path, want)
		}
	}
}

func TestExportInventory(t *testing.T) {
	// Arrange.
	root := t.TempDir()
	mustRun(t, root, nil, "git", "init", "-q")
	for _, file := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
		write(t, filepath.Join(root, file), []byte("module example.invalid/fixture\n"))
	}
	mustRun(t, root, nil, "git", "add", "go.mod", "tools/go.mod")
	// Act and assert. A missing module is diagnosed even if both inventories omit it.
	if err := validateIndex(t, root); err == nil || !strings.Contains(err.Error(), "missing indexed module") {
		t.Fatalf("module: %v", err)
	}
	mustRun(t, root, nil, "git", "add", ".")
	file := filepath.Join(root, "new.go")
	write(t, file, []byte("package fixture\n"))
	if err := validateIndex(t, root); err == nil || !strings.Contains(err.Error(), "unindexed source") {
		t.Fatalf("untracked: %v", err)
	}
	mustRun(t, root, nil, "git", "add", "new.go")
	if err := validateIndex(t, root); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := validateIndex(t, root); err == nil || !strings.Contains(err.Error(), "incomplete indexed source") {
		t.Fatalf("missing file: %v", err)
	}
}

func TestIgnoredGoSourceRequiresIndex(t *testing.T) {
	// Arrange an active Go file hidden by .gitignore.
	root := t.TempDir()
	mustRun(t, root, nil, "git", "init", "-q")
	for _, file := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
		write(t, filepath.Join(root, file), []byte("module example.invalid/fixture\n"))
	}
	write(t, filepath.Join(root, ".gitignore"), []byte("dist/\n"))
	mustRun(t, root, nil, "git", "add", ".")
	write(
		t,
		filepath.Join(root, "integration/consumer/dist/ninth_test.go"),
		[]byte(
			"//go:build integration\n\npackage dist\nimport \"testing\"\nfunc TestIntegrationNinth(t *testing.T){}\n",
		),
	)
	// Act.
	err := validateIndex(t, root)
	// Assert.
	if err == nil || !strings.Contains(err.Error(), "ninth_test.go") {
		t.Fatalf("lost ignored Go test: %v", err)
	}
}

func TestNestedCheckoutGoSourceRequiresIndex(t *testing.T) {
	// Arrange a nested repository without a nested Go module.
	root := t.TempDir()
	mustRun(t, root, nil, "git", "init", "-q")
	for _, file := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
		write(t, filepath.Join(root, file), []byte("module example.invalid/fixture\n"))
	}
	mustRun(t, root, nil, "git", "add", ".")
	nested := "integration/consumer/addons"
	mustRun(t, root, nil, "git", "init", "-q", nested)
	write(
		t,
		filepath.Join(root, nested, "extra_test.go"),
		[]byte(
			"//go:build integration\n\npackage addons\nimport \"testing\"\nfunc TestIntegrationNinth(t *testing.T){}\n",
		),
	)
	// Act.
	err := validateIndex(t, root)
	// Assert.
	if err == nil || !strings.Contains(err.Error(), "addons/extra_test.go") {
		t.Fatalf("lost nested Go test: %v", err)
	}
}

func TestHiddenPackageGoSourceRequiresIndex(t *testing.T) {
	// Arrange an explicitly imported hidden package. Its init changes observable behavior.
	root := t.TempDir()
	mustRun(t, root, nil, "git", "init", "-q")
	for _, file := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
		write(t, filepath.Join(root, file), []byte("module example.invalid/fixture\n\ngo 1.27.5\n"))
	}
	write(t, filepath.Join(root, ".impl/core.go"), []byte("package impl\nvar Value=1\n"))
	write(
		t,
		filepath.Join(root, "use.go"),
		[]byte("package fixture\nimport \"example.invalid/fixture/.impl\"\nvar Value=impl.Value\n"),
	)
	mustRun(t, root, nil, "git", "add", ".")
	write(t, filepath.Join(root, ".impl/config.go"), []byte("package impl\nfunc init(){ Value=2 }\n"))
	// Act.
	files := mustRun(t, root, nil, "go", "list", "-f", "{{.GoFiles}}", "./.impl")
	err := validateIndex(t, root)
	// Assert.
	if !strings.Contains(files, "config.go") || err == nil || !strings.Contains(err.Error(), ".impl/config.go") {
		t.Fatalf("hidden files %s, index error %v", files, err)
	}
}

func TestNativeSourceRequiresIndex(t *testing.T) {
	// Arrange a package with an indexed cgo entry point.
	root := t.TempDir()
	mustRun(t, root, nil, "git", "init", "-q")
	for _, file := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
		write(t, filepath.Join(root, file), []byte("module example.invalid/fixture\n\ngo 1.27.5\n"))
	}
	write(t, filepath.Join(root, "use.go"), []byte("package fixture\nimport \"C\"\n"))
	mustRun(t, root, nil, "git", "add", ".")
	write(t, filepath.Join(root, "extra.c"), []byte("int marker;\n"))
	// Act.
	files := mustRun(t, root, nil, "go", "list", "-f", "{{.CFiles}}", ".")
	err := validateIndex(t, root)
	// Assert.
	if !strings.Contains(files, "extra.c") || err == nil || !strings.Contains(err.Error(), "extra.c") {
		t.Fatalf("native files %s, validation %v", files, err)
	}
}

func TestEmbeddedSourceRequiresIndex(t *testing.T) {
	for _, tc := range []struct{ file, header, field string }{
		{"schema.go", "package embedsql", "EmbedFiles"},
		{"schema_test.go", "//go:build integration\n\npackage embedsql", "TestEmbedFiles"},
		{"external_test.go", "//go:build integration\n\npackage embedsql_test", "XTestEmbedFiles"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			// Arrange. The glob still succeeds in an incomplete export.
			root := t.TempDir()
			mustRun(t, root, nil, "git", "init", "-q")
			for _, file := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
				write(t, filepath.Join(root, file), []byte("module example.invalid/fixture\n\ngo 1.27.5\n"))
			}
			write(t, filepath.Join(root, "embedsql/base.go"), []byte("package embedsql\n"))
			write(t, filepath.Join(root, "embedsql", tc.file), []byte(tc.header+`

import "embed"

//go:embed migrations/*.sql
var Schema embed.FS
`))
			write(t, filepath.Join(root, "embedsql/migrations/001.sql"), []byte("CREATE TABLE t(id int);"))
			write(t, filepath.Join(root, ".gitignore"), []byte("002.sql\n"))
			mustRun(t, root, nil, "git", "add", ".")
			name := "embedsql/migrations/002.sql"
			write(t, filepath.Join(root, name), []byte("ALTER TABLE t ADD COLUMN body text;"))
			// Act.
			files := mustRun(
				t,
				root,
				nil,
				"go",
				"list",
				"-test",
				"-tags=integration",
				"-f",
				"{{."+tc.field+"}}",
				"./embedsql",
			)
			missing := validateIndex(t, root)
			write(t, filepath.Join(root, ".gitignore"), nil)
			mustRun(t, root, nil, "git", "add", name)
			complete := validateIndex(t, root)
			// Assert.
			if !strings.Contains(files, "002.sql") || missing == nil || !strings.Contains(missing.Error(), name) ||
				complete != nil {
				t.Fatalf("embedded %s, missing %v, complete %v", files, missing, complete)
			}
		})
	}
}
