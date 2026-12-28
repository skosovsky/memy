//go:build e2e

package tools_test

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/mod/semver"
)

func TestE2EPublishedRelease(t *testing.T) {
	version := os.Getenv("MEMY_REF")
	if version == "" {
		version = "v0.5.1"
	}
	paths := []string{modulePath, modulePath + "/integration/consumer", modulePath + "/tools"}
	env := []string{
		"GOENV=off",
		"GOFLAGS=-modcacherw",
		"GOPROXY=https://proxy.golang.org",
		"GONOPROXY=none",
		"GOPRIVATE=none",
		"GONOSUMDB=none",
		"GOSUMDB=sum.golang.org",
		"GOMODCACHE=" + filepath.Join(t.TempDir(), "modcache"),
	}
	consume(t, version, env, paths)
	if semver.Compare(version, "v0.5.0") < 0 {
		t.Logf("%s predates standalone adapters", version)
		return
	}
	importAdapters(t, version, env, true)
}
