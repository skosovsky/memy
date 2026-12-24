//go:build integration

package tools_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

func TestIntegrationReleaseArtifacts(t *testing.T) {
	// By default, validate a disposable candidate; environment inputs allow manual candidate inspection.
	source := os.Getenv("MEMY_CANDIDATE")
	version := os.Getenv("MEMY_RELEASE_VERSION")
	proxy := os.Getenv("MEMY_ARTIFACT_PROXY")
	if source == "" {
		source = sourceCandidate(t, rootDir(t))
		version = "v0.0.999"
	}
	if version == "" {
		t.Fatal("candidate version missing")
	}
	if proxy == "" {
		proxy = filepath.Join(t.TempDir(), "proxy")
	}
	if err := validateCandidate(t, source); err != nil {
		t.Fatal(err)
	}
	// Arrange: standard x/mod artifact construction; no homemade ZIP format.
	paths := artifactProxy(t, source, version, proxy)
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(proxy)}).String()
	env := []string{
		"GOENV=off",
		"GOFLAGS=-modcacherw",
		"GOPROXY=" + uri + ",https://proxy.golang.org",
		"GONOPROXY=none",
		"GONOSUMDB=github.com/skosovsky/memy,github.com/skosovsky/memy/*",
		"GOSUMDB=sum.golang.org",
		"GOMODCACHE=" + filepath.Join(t.TempDir(), "modcache"),
	}
	// Act / Assert: actual external Go resolution, compilation and executable example.
	consume(t, version, env, paths)
	importAdapters(t, version, env)
	runDomainExample(t, version, env)
}

// runDomainExample copies the published example into another module. It must run
// there without cgo and without a database driver in the build.
func runDomainExample(t *testing.T, version string, env []string) {
	t.Helper()
	// Arrange.
	dir := t.TempDir()
	env = append(slices.Clone(env), "CGO_ENABLED=0")
	mustRun(t, dir, env, goBinary(), "mod", "init", "example.invalid/domain")
	mustRun(t, dir, env, goBinary(), "mod", "edit", "-require="+modulePath+"@"+version)
	archive := unpack(t, dir, env, modulePath, version)
	sources, err := filepath.Glob(filepath.Join(archive, "examples/domain/*.go"))
	if err != nil || len(sources) == 0 {
		t.Fatalf("published example: %v %v", sources, err)
	}
	for _, source := range sources {
		if !strings.HasSuffix(source, "_test.go") {
			write(t, filepath.Join(dir, filepath.Base(source)), read(t, source))
		}
	}
	mustRun(t, dir, env, goBinary(), "mod", "tidy")
	// Act.
	out := mustRun(t, dir, env, goBinary(), "run", ".")
	packages := mustRun(t, dir, env, goBinary(), "list", "-deps", ".")
	// Assert.
	for _, line := range []string{
		"After Remember and Accept: no canonical record.",
		"First Commit: revision 1, 15 minutes, ticket 101.",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in\n%s", line, out)
		}
	}
	if !strings.Contains(packages, modulePath+"/store/memory") || strings.Contains(packages, "sqlite") {
		t.Errorf("unexpected packages:\n%s", packages)
	}
}

// importAdapters builds a program for each bridge package alone, from an empty
// module and the published archives. One must not bring in the other, toolsy or a
// database driver.
func importAdapters(t *testing.T, version string, env []string) {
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
			mustRun(t, dir, env, goBinary(), "mod", "edit",
				"-require="+consumer+"@"+version, "-require="+modulePath+"@"+version)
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
			for _, path := range unwanted {
				if strings.Contains(packages, path) || strings.Contains(manifest, path) {
					t.Errorf("%s brings in %s\n%s\n%s", name, path, manifest, packages)
				}
			}
		})
	}
}

// TestIntegrationRootModuleHasNoNeighbours keeps the core independent: only the
// optional consumer module may require ragy, contexty or toolsy.
func TestIntegrationRootModuleHasNoNeighbours(t *testing.T) {
	// Act.
	graph := mustRun(t, rootDir(t), nil, goBinary(), "list", "-m", "all")
	packages := mustRun(t, rootDir(t), nil, goBinary(), "list", "-test", "-deps", "./...")
	// Assert.
	for _, name := range []string{"ragy", "contexty", "toolsy"} {
		if strings.Contains(graph+packages, "github.com/skosovsky/"+name) {
			t.Errorf("the root module depends on %s", name)
		}
	}
}

func TestIntegrationVersionedExamples(t *testing.T) {
	// Arrange two incompatible root archives in an isolated proxy.
	proxy := t.TempDir()
	env := []string{
		"GOENV=off",
		"GOFLAGS=-modcacherw",
		"GOPROXY=" + (&url.URL{Scheme: "file", Path: proxy}).String(),
		"GONOPROXY=none",
		"GONOSUMDB=" + modulePath,
		"GOMODCACHE=" + t.TempDir(),
	}
	versions := []string{"v0.0.1", "v0.0.2"}
	examples := map[string][]byte{}
	for i, version := range versions {
		root := t.TempDir()
		write(t, filepath.Join(root, "Makefile"), []byte("modules:\n\t@echo .\n"))
		write(t, filepath.Join(root, "go.mod"), []byte("module "+modulePath+"\n\ngo 1.27.5\n"))
		write(
			t,
			filepath.Join(root, "api.go"),
			[]byte("package memy\nfunc Stage(value "+[]string{"string", "int"}[i]+"){}\n"),
		)
		write(
			t,
			filepath.Join(root, "examples/lifecycle/main.go"),
			[]byte(
				"package main\nimport \""+modulePath+"\"\nfunc main(){memy.Stage("+[]string{"\"value\"", "42"}[i]+")}\n",
			),
		)
		artifactProxy(t, root, version, proxy)
		client := t.TempDir()
		mustRun(t, client, env, "go", "mod", "init", "example.invalid/profile")
		archived := unpack(t, client, env, modulePath, version)
		examples[version] = read(t, filepath.Join(archived, "examples/lifecycle/main.go"))
	}
	for _, version := range versions {
		client := t.TempDir()
		mustRun(t, client, env, "go", "mod", "init", "example.invalid/control")
		mustRun(t, client, env, "go", "mod", "edit", "-require="+modulePath+"@"+version)
		for origin, example := range examples {
			// Act.
			write(t, filepath.Join(client, "main.go"), example)
			out, err := command(t, client, env, "go", "build", "-mod=mod", ".")
			// Assert. Crossed examples must fail for the signature itself.
			if (origin == version) != (err == nil) || (err != nil && !strings.Contains(out, "cannot use")) {
				t.Fatalf("root %s example %s: %v %s", version, origin, err, out)
			}
		}
	}
}

func TestIntegrationConsumerInventory(t *testing.T) {
	// Arrange a complete consumer with an extra package and a ninth scenario.
	dir := t.TempDir()
	write(t, filepath.Join(dir, "go.mod"), []byte("module "+consumerPath+"\n\ngo 1.27.5\n"))
	for _, prefix := range []string{"TestIntegration", "TestE2E"} {
		var code strings.Builder
		code.WriteString("package consumer\nimport \"testing\"\n")
		for _, scenario := range requiredScenarios(prefix) {
			code.WriteString("func " + strings.Split(scenario, "#")[1] + "(t *testing.T){}\n")
		}
		write(t, filepath.Join(dir, prefix+"_test.go"), []byte(code.String()))
	}
	write(
		t,
		filepath.Join(dir, "new tests_test.go"),
		[]byte("package consumer\nimport alpha \"testing\"\nfunc TestOrdinary(t *alpha.T){}\n"),
	)
	nested := filepath.Join(dir, "nested", "more_test.go")
	write(
		t,
		nested,
		[]byte(
			"//go:build integration\n\npackage nested\nimport \"testing\"\nfunc TestIntegrationExtra(t *testing.T){}\n",
		),
	)
	// Act and assert each profile independently.
	for tag, prefix := range map[string]string{"integration": "TestIntegration", "e2e": "TestE2E"} {
		expected := inventory(t, dir, nil, tag, prefix)
		out := mustRun(t, dir, nil, "go", "test", "-json", "-race", "-count=1", "-tags="+tag, "-run=^"+prefix, "./...")
		if err := compareEvents(expected, out); err != nil {
			t.Fatal(err)
		}
		if checkTaggedName("TestNinth", prefix) == nil || checkTaggedName(prefix+"Extra", prefix) != nil {
			t.Fatalf("incorrect %s test filter", tag)
		}
		if tag == "integration" {
			if !expected[consumerPath+"/nested#TestIntegrationExtra"] {
				t.Fatal("missing ninth scenario")
			}
			lost := mustRun(t, dir, nil, "go", "test", "-json", "-race", "-count=1", "-tags="+tag, "-run=^"+prefix, ".")
			if compareEvents(expected, lost) == nil {
				t.Fatal("missing package accepted")
			}
		}
		first := requiredScenarios(prefix)[0]
		delete(expected, first)
		expected[consumerPath+"#"+prefix+"Other"] = true
		if requireBaseline(expected, prefix) == nil || compareEvents(expected, out) == nil {
			t.Fatal("substituted baseline accepted")
		}
	}
}

func TestIntegrationNestedArchives(t *testing.T) {
	// Arrange a consumer with its own independent child module.
	source, proxy := t.TempDir(), t.TempDir()
	const child = consumerPath + "/nested"
	const version = "v0.5.0"
	write(
		t,
		filepath.Join(source, "Makefile"),
		[]byte("modules:\n\t@printf '.\\nintegration/consumer\\nintegration/consumer/nested\\n'\n"),
	)
	write(t, filepath.Join(source, "LICENSE"), []byte("root license\n"))
	for dir, name := range map[string]string{".": modulePath, "integration/consumer": consumerPath, "integration/consumer/nested": child} {
		write(t, filepath.Join(source, dir, "go.mod"), []byte("module "+name+"\n\ngo 1.27.5\n"))
		write(t, filepath.Join(source, dir, "api.go"), []byte("package fixture\n"))
	}
	// Act.
	artifactProxy(t, source, version, proxy)
	// Assert each ZIP inherits the root license and contains its own Go sources.
	for _, name := range []string{consumerPath, child} {
		archive, err := zip.OpenReader(filepath.Join(proxy, name, "@v", version+".zip"))
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		prefix := name + "@" + version + "/"
		license, err := fs.ReadFile(&archive.Reader, prefix+"LICENSE")
		if err != nil || string(license) != "root license\n" {
			t.Errorf("license in %s: %s %v", name, license, err)
		}
		if _, err := fs.ReadFile(&archive.Reader, prefix+"api.go"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIntegrationExternalDependency(t *testing.T) {
	// Arrange a separate module with a shared name prefix.
	base := t.TempDir()
	path := filepath.Join(base, "go.mod")
	dep := modulePath + "-extra"
	write(
		t,
		path,
		[]byte("module "+consumerPath+"\n\ngo 1.27.5\n\nrequire "+dep+" v1.2.3\n\nreplace "+dep+" => ../extra\n"),
	)
	// Act.
	rewriteFixtureManifest(t, base)
	// Assert.
	if got := string(
		read(t, path),
	); !strings.Contains(got, dep+" v1.2.3") ||
		!strings.Contains(got, dep+" => ../extra") {
		t.Fatalf("changed external dependency: %s", got)
	}
}

func validateCandidate(t *testing.T, root string) error {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
		if indexErr := validateIndex(t, root); indexErr != nil {
			return indexErr
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	dirs := map[string]bool{}
	for dir := range strings.FieldsSeq(mustRun(t, root, nil, "make", "--no-print-directory", "-s", "modules")) {
		if dirs[dir] {
			return fmt.Errorf("duplicate candidate module %s", dir)
		}
		dirs[dir] = true
	}
	for _, dir := range []string{".", "integration/consumer", "tools"} {
		if !dirs[dir] {
			return fmt.Errorf("missing candidate module %s", dir)
		}
	}
	return checkCandidateModules(t, root, dirs)
}

func checkCandidateModules(t *testing.T, root string, dirs map[string]bool) error {
	t.Helper()
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != root && (entry.Name() == "vendor" || strings.HasPrefix(entry.Name(), ".")) {
			return filepath.SkipDir
		}
		if entry.Name() != "go.mod" {
			return nil
		}
		dir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		found[dir] = true
		want := modulePath
		if dir != "." {
			want += "/" + filepath.ToSlash(dir)
		}
		if !entry.Type().IsRegular() || modfile.ModulePath(read(t, path)) != want {
			return fmt.Errorf("invalid candidate manifest %s", path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !maps.Equal(dirs, found) {
		return fmt.Errorf("candidate inventory mismatch: listed %v found %v", dirs, found)
	}
	return nil
}

func TestIntegrationIncompleteCandidate(t *testing.T) {
	// Arrange a candidate without tools, including when no index is available.
	root := t.TempDir()
	write(t, filepath.Join(root, "Makefile"), []byte("modules:\n\t@echo . integration/consumer\n"))
	// Act.
	err := validateCandidate(t, root)
	// Assert.
	if err == nil || !strings.Contains(err.Error(), "missing candidate module tools") {
		t.Fatalf("incomplete candidate: %v", err)
	}
}

func TestIntegrationTaggedDeclarations(t *testing.T) {
	// Arrange a runnable TestMain and an actual package entry point in separate files.
	dir := t.TempDir()
	write(t, filepath.Join(dir, "suite_test.go"), []byte(`package fixture
import "testing"
func TestMain(t *testing.T){}
func TestIntegrationCase(t *testing.T){}
func BenchmarkOther(b *testing.B){}
func FuzzOther(f *testing.F){}
func Example() {
 // Output: example
}
`))
	write(
		t,
		filepath.Join(dir, "main_test.go"),
		[]byte("package fixture_test\nimport \"testing\"\nfunc TestMain(m *testing.M){m.Run()}\n"),
	)
	packages := fmt.Sprintf(
		`{"Dir":%q,"ImportPath":"fixture","TestGoFiles":["suite_test.go"],"XTestGoFiles":["main_test.go"]}`,
		dir,
	)
	// Act.
	rows := declaredScenarios(t, packages)
	// Assert.
	got := map[string]bool{}
	for _, row := range rows {
		if row[2] != "suite_test.go" {
			t.Fatalf("entry point classified as scenario %v", row)
		}
		got[row[1]] = checkTaggedName(row[1], "TestIntegration") == nil
	}
	want := map[string]bool{
		"TestMain":            false,
		"TestIntegrationCase": true,
		"BenchmarkOther":      false,
		"FuzzOther":           false,
		"Example":             false,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("wrong filter: %v", got)
	}
}

func TestIntegrationEmbeddedArchive(t *testing.T) {
	// Arrange. Go embeds both files, but module ZIPs omit vendored packages.
	base := t.TempDir()
	m := module.Version{Path: consumerPath, Version: "v0.5.0"}
	write(t, filepath.Join(base, "go.mod"), []byte("module "+m.Path+"\n\ngo 1.27.5\n"))
	write(t, filepath.Join(base, "assets.go"), []byte(`package assets
import "embed"
//go:embed data
var Assets embed.FS
`))
	write(t, filepath.Join(base, "data/base.json"), []byte("{}"))
	const missing = "data/vendor/foo/config.json"
	write(t, filepath.Join(base, missing), []byte("{}"))
	// Act.
	embedded := mustRun(t, base, nil, "go", "list", "-f", "{{.EmbedFiles}}", ".")
	var archive bytes.Buffer
	if err := modzip.CreateFromDir(&archive, m, base); err != nil {
		t.Fatal(err)
	}
	err := checkSources(base, archive.Bytes(), m.String()+"/", ".", []string{"."})
	// Assert.
	if !strings.Contains(embedded, missing) || err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("embedded %s, archive check %v", embedded, err)
	}
}
