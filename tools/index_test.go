//go:build !e2e || integration

package tools_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validateIndex(t *testing.T, root string) error {
	t.Helper()
	indexed, err := command(t, root, nil, "git", "ls-files", "--cached", "-z")
	if err != nil {
		return fmt.Errorf("Git index unavailable: %w", err)
	}
	tracked := map[string]bool{}
	for name := range strings.SplitSeq(indexed, "\x00") {
		if name == "" {
			continue
		}
		tracked[name] = true
		info, statErr := os.Lstat(filepath.Join(root, name))
		if statErr != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("incomplete indexed source %s", name)
		}
	}
	for _, manifest := range []string{"go.mod", "tools/go.mod", "integration/consumer/go.mod"} {
		if !tracked[manifest] {
			return fmt.Errorf("missing indexed module %s", manifest)
		}
	}
	if err := checkSourceTree(root, tracked); err != nil {
		return err
	}
	return checkEmbeddedSources(t, root, tracked)
}

// Git can collapse a nested checkout to one directory even when go list
// still discovers that directory's packages inside the parent module.
func checkSourceTree(root string, tracked map[string]bool) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || path == filepath.Join(root, ".cursor", "tasks") {
				return filepath.SkipDir
			}
			return nil
		}
		if !buildInput(entry.Name()) {
			return nil
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !tracked[filepath.ToSlash(name)] {
			return fmt.Errorf("unindexed source, cannot export: %s", name)
		}
		return nil
	})
}

// Include the native extensions accepted by go/build as well as Go source.
func buildInput(name string) bool {
	switch filepath.Ext(name) {
	case ".go",
		".c",
		".cc",
		".cpp",
		".cxx",
		".m",
		".h",
		".hh",
		".hpp",
		".hxx",
		".f",
		".F",
		".for",
		".f90",
		".s",
		".S",
		".sx",
		".swig",
		".swigcxx",
		".syso":
		return true
	}
	return filepath.Base(name) == "go.mod" || filepath.Base(name) == "go.sum"
}

// Ask Go to resolve globs and recursive directory matches, including ignored
// files. Inspect each package directly so ./... cannot hide imported packages.
func checkEmbeddedSources(t *testing.T, root string, tracked map[string]bool) error {
	t.Helper()
	checked := map[string]bool{}
	for name := range tracked {
		dir := filepath.Dir(name)
		if checked[dir] || !strings.HasSuffix(name, ".go") {
			continue
		}
		data := read(t, filepath.Join(root, name))
		if !strings.Contains(string(data), "//go:embed") {
			continue
		}
		checked[dir] = true
		for _, tag := range []string{"", "integration", "e2e", "live", "fuzz"} {
			for _, race := range []string{"-race=false", "-race=true"} {
				if err := checkEmbeddedProfile(t, root, dir, tracked, tag, race); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkEmbeddedProfile(t *testing.T, root, dir string, tracked map[string]bool, tag, race string) error {
	t.Helper()
	out, err := command(
		t,
		filepath.Join(root, dir),
		nil,
		"go",
		"list",
		"-test",
		"-mod=readonly",
		"-e",
		race,
		"-tags="+tag,
		"-json=EmbedFiles,TestEmbedFiles,XTestEmbedFiles,Error",
		".",
	)
	if err != nil {
		return fmt.Errorf("list embedded files in %s: %w: %s", dir, err, out)
	}
	decoder := json.NewDecoder(strings.NewReader(out))
	if !decoder.More() {
		return fmt.Errorf("empty embed inventory for %s", dir)
	}
	for decoder.More() {
		if err := checkEmbeddedPackage(decoder, dir, tracked); err != nil {
			return err
		}
	}
	return nil
}

func checkEmbeddedPackage(decoder *json.Decoder, dir string, tracked map[string]bool) error {
	var pkg struct {
		EmbedFiles      []string `json:"EmbedFiles"`
		TestEmbedFiles  []string `json:"TestEmbedFiles"`
		XTestEmbedFiles []string `json:"XTestEmbedFiles"`
		Error           *struct {
			Err string `json:"Err"`
		} `json:"Error"`
	}
	if err := decoder.Decode(&pkg); err != nil {
		return fmt.Errorf("decode embedded files in %s: %w", dir, err)
	}
	if pkg.Error != nil && !strings.Contains(pkg.Error.Err, "build constraints exclude all Go files") {
		return fmt.Errorf("embedded files in %s: %s", dir, pkg.Error.Err)
	}
	for _, files := range [][]string{pkg.EmbedFiles, pkg.TestEmbedFiles, pkg.XTestEmbedFiles} {
		for _, file := range files {
			name := filepath.ToSlash(filepath.Join(dir, file))
			if !tracked[name] {
				return fmt.Errorf("unindexed source, cannot export: %s", name)
			}
		}
	}
	return nil
}
