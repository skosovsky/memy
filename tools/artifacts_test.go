//go:build integration || e2e

package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

const modulePath = "github.com/skosovsky/memy"

func consume(t *testing.T, version string, env []string, paths []string) {
	t.Helper()
	dir := t.TempDir()
	mustRun(t, dir, env, goBinary(), "mod", "init", "example.invalid/releaseconsumer")
	for _, path := range paths {
		mustRun(t, dir, env, goBinary(), "mod", "edit", "-require="+path+"@"+version)
	}
	archives := map[string]string{}
	for _, path := range paths {
		archives[path] = unpack(t, dir, env, path, version)
	}
	imports := map[string]bool{}
	for _, path := range paths {
		// Compile library, executable and test-only modules without running repository tests.
		mustRun(t, dir, env, goBinary(), "test", "-mod=mod", "-run=^$", path+"/...")
		packages := strings.FieldsSeq(
			mustRun(
				t,
				dir,
				env,
				goBinary(),
				"list",
				"-mod=mod",
				"-f",
				`{{if and (ne .Name "main") (or .GoFiles .CgoFiles)}}{{.ImportPath}}{{end}}`,
				path+"/...",
			),
		)
		for p := range packages {
			if !strings.Contains(p, "/internal/") {
				imports[p] = true
			}
		}
	}
	var code strings.Builder
	code.WriteString("package consumer\nimport (\n")
	for path := range imports {
		fmt.Fprintf(&code, "_ %q\n", path)
	}
	code.WriteString(")\n")
	write(t, filepath.Join(dir, "consumer.go"), []byte(code.String()))
	mustRun(t, dir, env, goBinary(), "mod", "tidy")
	// Tidy removes modules containing only commands/tests; still verify their exact versions.
	for _, path := range paths {
		mustRun(t, dir, env, goBinary(), "mod", "edit", "-require="+path+"@"+version)
	}
	mustRun(t, dir, env, goBinary(), "mod", "download")
	checkResolvedModules(t, dir, env, paths, version)
	mustRun(t, dir, env, goBinary(), "test", "-race", "-count=1", "./...")
	mustRun(t, dir, env, goBinary(), "build", "./...")
	// Execute the repository onboarding against artifacts, not local source replacements.
	example := read(t, filepath.Join(archives[modulePath], "examples/lifecycle/main.go"))
	write(t, filepath.Join(dir, "cmd/demo/main.go"), example)
	mustRun(t, dir, env, goBinary(), "run", "./cmd/demo")
	verifyConsumer(t.Context(), t, archives[modulePath+"/integration/consumer"], version, env)
}

func checkResolvedModules(t *testing.T, dir string, env []string, paths []string, version string) {
	t.Helper()
	listed := mustRun(t, dir, env, goBinary(), "list", "-m", "-json", "all")
	decoder := json.NewDecoder(strings.NewReader(listed))
	seen := map[string]bool{}
	for decoder.More() {
		var m struct {
			Path    string `json:"Path"`
			Version string `json:"Version"`
			Replace any    `json:"Replace"`
		}
		if err := decoder.Decode(&m); err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			if m.Path == path {
				if m.Version != version || m.Replace != nil {
					t.Fatalf("wrong resolved dependency %+v", m)
				}
				seen[path] = true
			}
		}
	}
	if len(seen) != len(paths) {
		t.Fatal("missing published modules")
	}
}

// Each profile is derived from the selected immutable module archives.
func unpack(t *testing.T, work string, env []string, path, version string) string {
	t.Helper()
	raw := mustRun(t, work, env, goBinary(), "mod", "download", "-json", path+"@"+version)
	var fetched struct {
		Path    string `json:"Path"`
		Version string `json:"Version"`
		Zip     string `json:"Zip"`
	}
	if err := json.Unmarshal([]byte(raw), &fetched); err != nil {
		t.Fatal(err)
	}
	if fetched.Path != path || fetched.Version != version || fetched.Zip == "" {
		t.Fatalf("unexpected download %s %s", fetched.Path, fetched.Version)
	}
	target := filepath.Join(t.TempDir(), "source")
	if err := modzip.Unzip(target, module.Version{Path: path, Version: version}, fetched.Zip); err != nil {
		t.Fatal(err)
	}
	manifest, err := modfile.Parse("go.mod", read(t, filepath.Join(target, "go.mod")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Module.Mod.Path != path || len(manifest.Replace) > 0 {
		t.Fatalf("invalid published manifest %s", path)
	}
	for _, req := range manifest.Require {
		if internalPath(req.Mod.Path) &&
			req.Mod.Version != version {
			t.Fatalf("internal dependency %s in %s", req.Mod, path)
		}
	}
	return target
}

func verifyConsumer(ctx context.Context, t *testing.T, source, version string, env []string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	pinned := pinnedVersions(t, source, version)
	mustGoContext(ctx, t, dir, env, "mod", "tidy")
	checkResolvedGraph(ctx, t, dir, env, version, pinned)
	for _, tag := range []string{"integration", "e2e"} {
		prefix := "TestIntegration"
		if tag == "e2e" {
			prefix = "TestE2E"
		}
		expected := inventory(t, source, env, tag, prefix)
		out := mustGoContext(
			ctx,
			t,
			dir,
			env,
			"test",
			"-json",
			"-tags="+tag,
			"-run=^"+prefix,
			"-race",
			"-count=1",
			"-timeout=30m",
			"./...",
		)
		if err := compareEvents(expected, out); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s %s: %v", version, tag, slices.Sorted(maps.Keys(expected)))
	}
}

func checkResolvedGraph(
	ctx context.Context,
	t *testing.T,
	dir string,
	env []string,
	version string,
	pinned map[string]string,
) {
	t.Helper()
	graph := mustGoContext(ctx, t, dir, env, "list", "-m", "-json", "all")
	decoder := json.NewDecoder(strings.NewReader(graph))
	found := false
	for {
		var item struct {
			Path    string `json:"Path"`
			Version string `json:"Version"`
			Dir     string `json:"Dir"`
			Replace any    `json:"Replace"`
		}
		err := decoder.Decode(&item)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if expected, ok := pinned[item.Path]; ok {
			if item.Version != expected {
				t.Fatalf("%s resolved %s instead of pinned %s", item.Path, item.Version, expected)
			}
			delete(pinned, item.Path)
		}
		if item.Replace != nil {
			t.Fatalf("published graph includes replacement: %s", item.Path)
		}
		if item.Path == modulePath {
			found = true

			if item.Version != version {
				t.Fatalf("resolved %s instead of %s", item.Version, version)
			}
		}
	}
	if len(pinned) != 0 {
		t.Fatalf("pinned modules missing from resolved graph: %v", pinned)
	}
	if !found {
		t.Fatal("memy missing from consumer graph")
	}
}

func pinnedVersions(t *testing.T, source, version string) map[string]string {
	t.Helper()
	data, readErr := os.ReadFile(filepath.Join(source, "go.mod"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	manifest, parseErr := modfile.Parse("go.mod", data, nil)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	pinned := make(map[string]string)
	for _, requirement := range manifest.Require {
		pinned[requirement.Mod.Path] = requirement.Mod.Version
	}
	if pinned[modulePath] != version {
		t.Fatalf("missing or incorrect root requirement: %q, want %s", pinned[modulePath], version)
	}
	return pinned
}

func mustGoContext(ctx context.Context, t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	out, err := commandContext(ctx, t, dir, env, goBinary(), args...)
	if err != nil {
		t.Fatalf("go %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

const consumerPath = modulePath + "/integration/consumer"

func requiredScenarios(prefix string) []string {
	names := []string{
		"TestIntegrationRagyToMemyScopedBoundedCancellation",
		"TestIntegrationRagyArtifactToContexty",
		"TestIntegrationMemyProjectionEnvelopeToContexty",
		"TestIntegrationToolkitsCompileSameGraph",
		"TestIntegrationContextyCompileHostMaterialization",
		"TestIntegrationContextyRemoveHostMappedMemoryArtifact",
		"TestE2ECanonicalRecallProjectedRagyContextyForget",
		"TestE2EPersistentCompiledContextManagedForget",
	}
	var selected []string
	for _, name := range names {
		if strings.HasPrefix(name, prefix) {
			selected = append(selected, consumerPath+"#"+name)
		}
	}
	return selected
}

func inventory(t *testing.T, source string, env []string, tag, prefix string) map[string]bool {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{}
	ordinary := ordinaryFiles(t, dir, env)
	packages := mustRun(t, dir, env, goBinary(), "list", "-json", "-mod=mod", "-race", "-tags="+tag, "./...")
	dec := json.NewDecoder(strings.NewReader(packages))
	for dec.More() {
		var pkg struct {
			ImportPath string `json:"ImportPath"`
		}
		if err := dec.Decode(&pkg); err != nil {
			t.Fatal(err)
		}
		expected[pkg.ImportPath] = true
	}
	for _, row := range declaredScenarios(t, packages) {
		pkg, name, file := row[0], row[1], row[2]
		if !ordinary[pkg+"/"+file] {
			if err := checkTaggedName(name, prefix); err != nil {
				t.Fatalf("%s#%s: %v", pkg, name, err)
			}
		}
		if strings.HasPrefix(name, prefix) {
			key := pkg + "#" + name
			if expected[key] {
				t.Fatalf("duplicate scenario %s", key)
			}
			expected[key] = true
		}
	}
	if err := requireBaseline(expected, prefix); err != nil {
		t.Fatal(err)
	}
	return expected
}

func requireBaseline(expected map[string]bool, prefix string) error {
	for _, name := range requiredScenarios(prefix) {
		if !expected[name] {
			return fmt.Errorf("missing baseline scenario %s", name)
		}
	}
	return nil
}

func compareEvents(expected map[string]bool, output string) error {
	actual := map[string]bool{}
	decoder := json.NewDecoder(strings.NewReader(output))
	for decoder.More() {
		var event struct {
			Action  string `json:"Action"`
			Package string `json:"Package"`
			Test    string `json:"Test"`
		}
		if err := decoder.Decode(&event); err != nil {
			return err
		}
		if event.Action == "fail" || (event.Action == "skip" && event.Test != "") {
			return fmt.Errorf("%s %s %s", event.Action, event.Package, event.Test)
		}
		if event.Test == "" && (event.Action == "pass" || event.Action == "skip") {
			actual[event.Package] = true
		}
		if event.Action == "pass" && event.Test != "" && !strings.Contains(event.Test, "/") {
			actual[event.Package+"#"+event.Test] = true
		}
	}
	if len(expected) == 0 || !maps.Equal(expected, actual) {
		return fmt.Errorf(
			"inventory mismatch: want %v got %v",
			slices.Sorted(maps.Keys(expected)),
			slices.Sorted(maps.Keys(actual)),
		)
	}
	return nil
}

func internalPath(path string) bool {
	return path == modulePath || strings.HasPrefix(path, modulePath+"/")
}

func declaredScenarios(t *testing.T, packages string) [][3]string {
	t.Helper()
	// Share Make's AST inventory, even if TestMain suppresses go test -list.
	cmd := exec.CommandContext(t.Context(), goBinary(), "run", filepath.Join(rootDir(t), "scripts", "discovery.go"))
	isolateProcess(cmd)
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Stdin = strings.NewReader(packages)
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("discover archive declarations: %v", err)
	}
	var rows [][3]string
	dec := json.NewDecoder(bytes.NewReader(data))
	for dec.More() {
		var row [3]string
		if err := dec.Decode(&row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return rows
}

func checkTaggedName(name, prefix string) error {
	if !strings.HasPrefix(name, prefix) {
		return fmt.Errorf("tagged test outside %s filter: %s", prefix, name)
	}
	return nil
}

func ordinaryFiles(t *testing.T, dir string, env []string) map[string]bool {
	t.Helper()
	ordinary := map[string]bool{}
	files := mustRun(
		t,
		dir,
		env,
		goBinary(),
		"list",
		"-mod=mod",
		"-race",
		"-json=ImportPath,TestGoFiles,XTestGoFiles",
		"./...",
	)
	base := json.NewDecoder(strings.NewReader(files))
	for base.More() {
		var pkg struct {
			ImportPath   string   `json:"ImportPath"`
			TestGoFiles  []string `json:"TestGoFiles"`
			XTestGoFiles []string `json:"XTestGoFiles"`
		}
		if err := base.Decode(&pkg); err != nil {
			t.Fatal(err)
		}
		for _, name := range slices.Concat(pkg.TestGoFiles, pkg.XTestGoFiles) {
			ordinary[pkg.ImportPath+"/"+name] = true
		}
	}
	return ordinary
}

func goBinary() string {
	if name := os.Getenv("GO"); name != "" {
		return name
	}
	return "go"
}

// importAdapters builds a program for each bridge package alone, from an empty
// module and the published archives. One must not bring in the other, toolsy or a
// database driver.
func importAdapters(t *testing.T, version string, env []string, published bool) {
	t.Helper()
	const consumer = modulePath + "/integration/consumer"
	for name, unwanted := range map[string][]string{
		"ragy":     {"github.com/skosovsky/contexty", "github.com/skosovsky/toolsy", "github.com/mattn/go-sqlite3"},
		"contexty": {"github.com/skosovsky/ragy", "github.com/skosovsky/toolsy", "github.com/mattn/go-sqlite3"},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			dir := t.TempDir()
			mustRun(t, dir, env, goBinary(), "mod", "init", "example.invalid/adapter")
			if published {
				mustRun(t, dir, env, goBinary(), "get", consumer+"/"+name+"@"+version)
			} else {
				mustRun(t, dir, env, goBinary(), "mod", "edit",
					"-require="+consumer+"@"+version, "-require="+modulePath+"@"+version)
			}
			write(t, filepath.Join(dir, "main.go"),
				fmt.Appendf(nil, "package main\n\nimport _ %q\n\nfunc main() {}\n", consumer+"/"+name))
			// Act.
			mustRun(t, dir, env, goBinary(), "mod", "tidy")
			mustRun(t, dir, env, goBinary(), "run", ".")
			packages := mustRun(t, dir, env, goBinary(), "list", "-deps", ".")
			manifest := string(read(t, filepath.Join(dir, "go.mod")))
			// Assert.
			if !strings.Contains(packages, "github.com/skosovsky/"+name+"/") &&
				!strings.Contains(packages, "github.com/skosovsky/"+name+"\n") {
				t.Fatalf("%s is not used: %s", name, packages)
			}
			checkResolvedModules(t, dir, env, []string{modulePath, consumer}, version)
			for _, path := range unwanted {
				if strings.Contains(packages, path) || strings.Contains(manifest, path) {
					t.Errorf("%s brings in %s\n%s\n%s", name, path, manifest, packages)
				}
			}
		})
	}
}
