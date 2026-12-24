//go:build !integration && !e2e

package tools_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func makeFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, path := range []string{"Makefile", "scripts/profile.py", "scripts/discovery.go"} {
		write(t, filepath.Join(root, path), read(t, filepath.Join(rootDir(t), path)))
	}
	write(t, filepath.Join(root, "go.mod"), []byte("module example.invalid/root\n"))
	return root
}

func TestMakeDiscoversModules(t *testing.T) {
	// Arrange: new modules need no registry or Git staging; hidden/vendor trees are excluded.
	root := makeFixture(t)
	for _, dir := range []string{"adapters/new", "examples/new", ".cache/ignored", "vendor/ignored", "adapters/new/vendor/ignored"} {
		write(t, filepath.Join(root, dir, "go.mod"), []byte("module example.invalid/fixture\n"))
	}
	// Act.
	actual := mustRun(t, root, nil, "make", "--no-print-directory", "-s", "modules")
	// Assert.
	if actual != ".\nadapters/new\nexamples/new" {
		t.Fatalf("discovered modules: %q", actual)
	}
}

func TestMakePropagatesToolFailures(t *testing.T) {
	for _, target := range []string{"test", "lint"} {
		t.Run(target, func(t *testing.T) {
			// Arrange: use the actual Make recipes with a failing tool.
			root := makeFixture(t)
			cmd := exec.CommandContext(t.Context(), "make", target)
			cmd.Dir = root
			cmd.Env = makeToolPath(t, root, "#!/bin/sh\nexit 1\n")
			// Act.
			out, err := cmd.CombinedOutput()
			// Assert.
			if err == nil {
				t.Fatalf("%s swallowed failure: %s", target, out)
			}
		})
	}
}

func TestMakeLintRejectsFormattingDiff(t *testing.T) {
	// Arrange: the pinned formatter returns a nonzero status when formatting differs.
	root := makeFixture(t)
	tool := filepath.Join(root, "golangci-lint")
	write(t, tool, []byte("#!/bin/sh\nif [ \"$1\" = fmt ]; then echo 'formatting differs'; exit 1; fi\n"))
	if err := os.Chmod(tool, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "make", "lint")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Act.
	out, err := cmd.CombinedOutput()
	// Assert.
	if err == nil || !strings.Contains(string(out), "formatting differs") {
		t.Fatalf("format gate: %v %s", err, out)
	}
}

func TestFuzzSelectsIndividualGoTargets(t *testing.T) {
	// Arrange: Go list output includes two fuzz targets, Unicode and tool diagnostics.
	root := makeFixture(t)
	tool := filepath.Join(root, "go")
	log := filepath.Join(root, "calls")
	write(t, tool, []byte(`#!/bin/sh
case "$1" in
list) echo example.invalid/fuzz ;;
run) printf '%s\n' '["example.invalid/fuzz","FuzzOne","f_test.go"]' '["example.invalid/fuzz","FuzzТекст","f_test.go"]' ;;
test) case " $* " in
*' -list='*) printf 'FuzzOne\nFuzzТекст\nok example.invalid/fuzz\n' ;;
*) printf '%s\n' "$*" >> "$CALLS"
   for arg in "$@"; do
       case "$arg" in -fuzz=*) name=${arg#-fuzz=^}; printf '{"Action":"pass","Package":"example.invalid/fuzz","Test":"%s"}\n' "${name%$}";; esac
   done ;;
esac ;;
esac
`))
	if err := os.Chmod(tool, 0700); err != nil {
		t.Fatal(err)
	}
	// Act: discover targets using the normal Go executable lookup.
	mustRun(
		t,
		root,
		[]string{"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"), "CALLS=" + log},
		"make",
		"fuzz",
	)
	// Assert: one anchored target per invocation, no broad pattern or diagnostic line.
	calls := string(read(t, log))
	if strings.Count(calls, "-fuzz=") != 2 || !strings.Contains(calls, "-fuzz=^FuzzOne$") ||
		!strings.Contains(calls, "-fuzz=^FuzzТекст$") || strings.Count(calls, "-fuzztime=30s") != 2 {
		t.Fatalf("incorrect fuzz selection: %s", calls)
	}
}

func TestFuzzStopsAfterCampaignFailure(t *testing.T) {
	// Arrange: listing succeeds; the first campaign fails before a second target.
	root := makeFixture(t)
	log := filepath.Join(root, "calls")
	cmd := exec.CommandContext(t.Context(), "make", "fuzz")
	cmd.Dir = root
	cmd.Env = append(makeToolPath(t, root, `#!/bin/sh
case "$1" in
list) echo example.invalid/fuzz ;;
run) printf '%s\n' '["example.invalid/fuzz","FuzzOne","f_test.go"]' '["example.invalid/fuzz","FuzzTwo","f_test.go"]' ;;
test) case " $* " in
*' -list='*) printf 'FuzzOne\nFuzzTwo\n' ;;
*) printf '%s\n' "$*" >> "$CALLS"; exit 7 ;;
esac ;;
esac
`), "CALLS="+log)
	// Act.
	out, err := cmd.CombinedOutput()
	// Assert: the pipeline propagates failure and does not start another campaign.
	if err == nil {
		t.Fatalf("campaign failure swallowed: %s", out)
	}
	calls := string(read(t, log))
	if strings.Count(calls, "-fuzz=") != 1 || !strings.Contains(calls, "-fuzz=^FuzzOne$") {
		t.Fatalf("unexpected campaigns: %s", calls)
	}
}

func TestMakeTaggedProfilesExcludeOrdinaryTests(t *testing.T) {
	// Arrange: an ordinary test fails if either tagged profile executes it.
	root := makeFixture(t)
	write(
		t,
		filepath.Join(root, "ordinary_test.go"),
		[]byte(
			"package fixture\nimport \"testing\"\nfunc TestOrdinary(t *testing.T) { t.Fatal(\"ordinary test executed\") }\n",
		),
	)
	for _, profile := range []struct{ tag, prefix string }{{"integration", "TestIntegration"}, {"e2e", "TestE2E"}} {
		code := "//go:build " + profile.tag + "\n\npackage fixture\nimport (\"os\"; \"testing\")\nfunc " + profile.prefix + "Marker(t *testing.T) { if err := os.WriteFile(os.Getenv(\"MARKER\"), []byte(\"executed\"),0600); err != nil { t.Fatal(err) } }\n"
		write(t, filepath.Join(root, profile.tag+"_test.go"), []byte(code))
		marker := filepath.Join(root, profile.tag+".marker")
		// Act.
		mustRun(t, root, []string{"MARKER=" + marker}, "make", "test-"+profile.tag)
		// Assert: tagged tests actually executed, without the ordinary failing test.
		if string(read(t, marker)) != "executed" {
			t.Fatal("tagged test did not execute")
		}
	}
}

func TestMakePublicationUsesAllModules(t *testing.T) {
	// Arrange: every discovered module belongs to the same inventory.
	root := makeFixture(t)
	for _, dir := range []string{"packages/new", "examples/demo", "tooling", "vendor/ignored", ".cache/ignored"} {
		write(t, filepath.Join(root, dir, "go.mod"), []byte("module example.invalid/fixture\n"))
	}
	// Act.
	actual := mustRun(t, root, nil, "make", "--no-print-directory", "-s", "modules")
	// Assert: a new library module requires no manually maintained list.
	if actual != ".\nexamples/demo\npackages/new\ntooling" {
		t.Fatalf("publication modules: %q", actual)
	}
}

func TestMakeStopsOnAnEarlierModuleFailure(t *testing.T) {
	for _, target := range []string{"test", "test-integration", "test-e2e", "lint", "bench", "cover", "fix", "test-live", "fuzz"} {
		t.Run(target, func(t *testing.T) {
			// Arrange: the first module fails, but a later module would succeed.
			root := makeFixture(t)
			write(t, filepath.Join(root, "packages/last/go.mod"), []byte("module example.invalid/last\n"))
			cmd := exec.CommandContext(t.Context(), "make", target)
			cmd.Dir = root
			cmd.Env = makeToolPath(
				t,
				root,
				"#!/bin/sh\nif [ \"$1\" = config ]; then exit 0; fi\ncase \"$PWD\" in */last) exit 0;; *) exit 1;; esac\n",
			)
			// Act.
			out, err := cmd.CombinedOutput()
			// Assert: successful later modules cannot hide an earlier failure.
			if err == nil {
				t.Fatalf("earlier module failure swallowed: %s", out)
			}
		})
	}
}

func makeToolPath(t *testing.T, root, script string) []string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	for _, name := range []string{"go", "golangci-lint"} {
		path := filepath.Join(bin, name)
		write(t, path, []byte(script))
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestMakeRejectsMissedProfile(t *testing.T) {
	// Arrange.
	root := makeFixture(t)
	write(t, filepath.Join(root, "lost_test.go"), []byte(`//go:build integration

package fixture
import "testing"
func TestLost(t *testing.T) {}
`))
	// Act.
	out, err := command(t, root, nil, "make", "test-integration")
	// Assert.
	if err == nil || !strings.Contains(out, "TestLost") || !strings.Contains(out, "outside filter") {
		t.Fatalf("missed discovery: %v %s", err, out)
	}
}

func TestMakeVulnerableFixture(t *testing.T) {
	// Arrange. Synthetic standard library entry in a file-only database.
	root := makeFixture(t)
	write(t, filepath.Join(root, "main.go"), []byte(`package main
import "strings"
func main(){println(strings.TrimSpace("fixture"))}
`))
	db := filepath.Join(rootDir(t), "tools/testdata/scan/db")
	// Act.
	out, err := command(t, root, []string{"GOPROXY=off", "VULN_DB=file://" + db}, "make", "vuln")
	// Assert.
	if err == nil || !strings.Contains(out, "GO-2099-0001") || !strings.Contains(out, "Error 3") {
		t.Fatalf("vulnerability: %v %s", err, out)
	}
}

func TestMakeRejectsUnreachableFiles(t *testing.T) {
	for _, tc := range []struct{ tag, target, code, reason string }{
		{"integration && e2e", "test", "func TestBoth(t *testing.T) {}", "outside all profiles"},
		{"!race && !fuzz", "fuzz", "func FuzzMissing(f *testing.F) {}", "outside campaigns"},
		{"race", "test", "func BenchmarkRaceOnly(b *testing.B) {}", "outside campaigns"},
		{"integration", "test-integration", "func BenchmarkTagged(b *testing.B) {}", "outside filter"},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			// Arrange.
			root := makeFixture(t)
			write(
				t,
				filepath.Join(root, "lost_test.go"),
				[]byte("//go:build "+tc.tag+"\n\npackage fixture\nimport \"testing\"\n"+tc.code+"\n"),
			)
			// Act.
			out, err := command(t, root, nil, "make", tc.target)
			// Assert.
			if err == nil || !strings.Contains(out, tc.reason) {
				t.Fatalf("lost group: %v %s", err, out)
			}
		})
	}
}

func TestMakeSameNameDifferentImplementation(t *testing.T) {
	// Arrange. The ordinary implementation must not hide the integration test.
	root := makeFixture(t)
	write(t, filepath.Join(root, "ordinary_test.go"), []byte(`//go:build !integration

package fixture
import "testing"
func TestMode(t *testing.T) {}
`))
	write(t, filepath.Join(root, "alternate_test.go"), []byte(`//go:build integration

package fixture
import "testing"
func TestMode(t *testing.T){t.Fatal("unselected implementation")}
`))
	// Act.
	out, err := command(t, root, nil, "make", "test-integration")
	// Assert.
	if err == nil || !strings.Contains(out, "outside filter") || !strings.Contains(out, "alternate_test.go") {
		t.Fatalf("lost tagged implementation: %v %s", err, out)
	}
}

func TestMakeDetectsHiddenSuite(t *testing.T) {
	// Arrange. TestMain prevents discovery and execution.
	root := makeFixture(t)
	write(t, filepath.Join(root, "hidden_test.go"), []byte(`//go:build integration

package fixture
import "testing"
func TestMain(m *testing.M) {}
func TestIntegrationLost(t *testing.T){ t.Fatal("missing") }
type NoOutput struct{}
func ExampleNoOutput() {}
`))
	// Act.
	out, err := command(t, root, nil, "make", "test-integration")
	// Assert.
	if err == nil || !strings.Contains(out, "TestIntegrationLost") || strings.Contains(out, "ExampleNoOutput") ||
		strings.Contains(out, "TestMain") {
		t.Fatalf("lost suite: %v %s", err, out)
	}
}

func TestMakeRejectsMaskedFailure(t *testing.T) {
	// Arrange. A broken TestMain discards the status returned by m.Run.
	root := makeFixture(t)
	write(t, filepath.Join(root, "masked_test.go"), []byte(`package fixture
import ("os"; "testing")
func TestMain(m *testing.M){ m.Run(); os.Exit(0) }
func TestLost(t *testing.T){ t.Fatal("masked") }
`))
	// Act.
	out, err := command(t, root, nil, "make", "test")
	// Assert.
	if err == nil || !strings.Contains(out, "failed JSON events") || !strings.Contains(out, "TestLost") {
		t.Fatalf("masked failure: %v %s", err, out)
	}
}
