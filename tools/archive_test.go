//go:build integration

package tools_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

func artifactProxy(t *testing.T, source, version, proxy string) []string {
	t.Helper()
	dirs := strings.Fields(mustRun(t, source, nil, "make", "--no-print-directory", "-s", "modules"))
	paths := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		base := filepath.Join(source, dir)
		data := read(t, filepath.Join(base, "go.mod"))
		manifest, err := modfile.Parse("go.mod", data, nil)
		if err != nil {
			t.Fatal(err)
		}
		path := manifest.Module.Mod.Path
		paths = append(paths, path)
		for _, r := range manifest.Replace {
			if internalPath(r.Old.Path) {
				t.Fatalf("development replacement in %s", path)
			}
		}
		for _, r := range manifest.Require {
			if internalPath(r.Mod.Path) && r.Mod.Version != version {
				t.Fatalf("wrong candidate dependency %s", r.Mod)
			}
		}
		escaped, err := module.EscapePath(path)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(proxy, escaped, "@v")
		base = licensedSource(t, source, base, dir)
		var archive bytes.Buffer
		if err := modzip.CreateFromDir(&archive, module.Version{Path: path, Version: version}, base); err != nil {
			t.Fatal(err)
		}
		checkModuleArchive(t, archive.Bytes(), path, version, dir, dirs)
		if err := checkSources(base, archive.Bytes(), path+"@"+version+"/", dir, dirs); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(target, version+".zip"), archive.Bytes())
		write(t, filepath.Join(target, version+".mod"), data)
		write(
			t,
			filepath.Join(target, version+".info"),
			fmt.Appendf(nil, `{"Version":%q,"Time":"2026-01-01T00:00:00Z"}`, version),
		)
		write(t, filepath.Join(target, "list"), []byte(version+"\n"))
	}
	return paths
}

func sourceCandidate(t *testing.T, root string) string {
	t.Helper()
	if err := validateIndex(t, root); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "source")
	// Export tracked current files, preserving edits under test but never ignored/untracked payload.
	for name := range strings.SplitSeq(mustRun(t, root, nil, "git", "ls-files", "-z"), "\x00") {
		if name == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) {
			t.Fatalf("incomplete indexed checkout: %s", name)
		}
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(target, name), data)
	}
	for dir := range strings.FieldsSeq(mustRun(t, target, nil, "make", "--no-print-directory", "-s", "modules")) {
		rewriteFixtureManifest(t, filepath.Join(target, dir))
	}

	return target
}

func rewriteFixtureManifest(t *testing.T, base string) {
	t.Helper()
	path := filepath.Join(base, "go.mod")
	m, err := modfile.Parse(path, read(t, path), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Require {
		if internalPath(r.Mod.Path) {
			if err = m.AddRequire(r.Mod.Path, "v0.0.999"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, r := range append([]*modfile.Replace(nil), m.Replace...) {
		if internalPath(r.Old.Path) {
			if err = m.DropReplace(r.Old.Path, r.Old.Version); err != nil {
				t.Fatal(err)
			}
		}
	}
	data, err := m.Format()
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, data)
}

func checkModuleArchive(t *testing.T, data []byte, path, version, dir string, dirs []string) {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	prefix := path + "@" + version + "/"
	for _, entry := range archive.File {
		if !strings.HasPrefix(entry.Name, prefix) {
			t.Fatalf("unexpected artifact path: %s", entry.Name)
		}
		name := strings.TrimPrefix(entry.Name, prefix)
		for _, child := range dirs {
			relative, err := filepath.Rel(dir, child)
			if err != nil {
				t.Fatal(err)
			}
			if relative == "." || relative == ".." || strings.HasPrefix(relative, "../") {
				continue
			}
			if strings.HasPrefix(name, filepath.ToSlash(relative)+"/") {
				t.Fatalf("nested module included in %s: %s", path, name)
			}
		}
	}
}

func checkSources(base string, data []byte, prefix, dir string, dirs []string) error {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	files := map[string]bool{}
	for _, entry := range archive.File {
		files[entry.Name] = true
	}
	return filepath.WalkDir(base, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" ||
				(path != base && slices.Contains(dirs, filepath.ToSlash(filepath.Join(dir, name)))) {
				return filepath.SkipDir
			}
			return nil
		}
		if name == ".git" {
			return nil
		}
		if !files[prefix+filepath.ToSlash(name)] {
			return fmt.Errorf("missing archived source %s", name)
		}
		return nil
	})
}

func licensedSource(t *testing.T, source, base, dir string) string {
	t.Helper()
	// Go inherits the repository license for a submodule without its own.
	if _, err := os.Stat(filepath.Join(base, "LICENSE")); os.IsNotExist(err) && dir != "." {
		if license, readErr := os.ReadFile(filepath.Join(source, "LICENSE")); readErr == nil {
			copyDir := t.TempDir()
			if copyErr := os.CopyFS(copyDir, os.DirFS(base)); copyErr != nil {
				t.Fatal(copyErr)
			}
			write(t, filepath.Join(copyDir, "LICENSE"), license)
			base = copyDir
		} else if !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
	}
	return base
}
