//go:build integration

package tools_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

func TestIntegrationSchemaThreeDrivers(t *testing.T) {
	// Arrange a fixed, published schema independent of future source migrations.
	tmp := t.TempDir()
	base := module.Version{Path: modulePath, Version: "v0.4.2"}
	var archive struct {
		Zip string `json:"Zip"`
		Sum string `json:"Sum"`
	}
	raw := mustRun(t, tmp, nil, "go", "mod", "download", "-json", base.String())
	if err := json.Unmarshal(
		[]byte(raw),
		&archive,
	); err != nil ||
		archive.Sum != "h1:Ez1ikgKZF+NRLZsa8FMWTB2tXKh1CeMP9hp7m3cf8ic=" {
		t.Fatalf("unexpected archive %s: %v", archive.Sum, err)
	}
	src := filepath.Join(tmp, "schema3")
	if err := modzip.Unzip(src, base, archive.Zip); err != nil {
		t.Fatal(err)
	}
	// Module archives unpack read-only. Only the two disposable manifests change.
	for _, file := range []string{"go.mod", "go.sum"} {
		if err := os.Chmod(filepath.Join(src, file), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(
		t,
		filepath.Join(src, "store/sqlite/driver_test.go"),
		read(t, filepath.Join(rootDir(t), "tools/testdata/schema3_test.go.txt")),
	)
	const driver = "github.com/mattn/go-sqlite3"
	for i, v := range []string{"v1.14.52", "v1.14.55", "v1.14.52"} {
		// Act in a fresh process against the same database.
		engine := "3.53.4"
		if i == 1 {
			engine = "3.55.0"
		}
		env := []string{
			"MEMY_ENGINE=" + engine,
			"MEMY_AUDIT_TEMP_DB=" + filepath.Join(tmp, "driver.db"),
			"MEMY_AUDIT_STEP=" + strconv.Itoa(i+1),
		}
		mustRun(t, src, env, "go", "get", driver+"@"+v)
		selected := mustRun(t, src, env, "go", "list", "-m", "-f", "{{.Version}}", driver)
		log := mustRun(t, src, env, "go", "test", "-count=1", "-v", "-run", "^TestUpstreamDriver$", "./store/sqlite")
		// Assert both pools ran, including the final rollback process.
		t.Log(v, log)
		if strings.TrimSpace(selected) != v || strings.Count(log, "sqlite="+engine+" journal=wal") != 2 {
			t.Fatal("unexpected driver or missing pool checks", selected)
		}
	}
}
