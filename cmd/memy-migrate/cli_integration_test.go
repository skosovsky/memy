//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Flags after a stray argument are not read. Without a refusal the command
// would only check the snapshot and still report success.
func TestIntegrationCommandRefusesStrayArgument(t *testing.T) {
	t.Parallel()
	// Arrange
	src, _, a := oldFixture(t)
	dir := t.TempDir()
	command, manifest := filepath.Join(dir, "memy-migrate"), filepath.Join(dir, "approval.json")
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-o", command, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(manifest, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := checksum(src)
	if err != nil {
		t.Fatal(err)
	}
	transfer := func(name string, extra ...string) (int, string, bool) {
		dst := filepath.Join(dir, name)
		args := append([]string{"-source", src, "-approval", manifest}, extra...)
		cmd := exec.CommandContext(t.Context(), command, append(args, "-out", dst)...)
		output, _ := cmd.Output()
		_, statErr := os.Lstat(dst)
		return cmd.ProcessState.ExitCode(), string(output), !errors.Is(statErr, os.ErrNotExist)
	}

	// Act
	code, output, created := transfer("stray.db", "stray")
	validCode, validOutput, validCreated := transfer("valid.db")

	// Assert
	if code != 1 || output != "" || created {
		t.Fatalf("stray argument: code=%d output=%q created=%v", code, output, created)
	}
	if validCode != 0 || validOutput == "" || !validCreated {
		t.Fatalf("valid: code=%d output=%q created=%v", validCode, validOutput, validCreated)
	}
	if after, sumErr := checksum(src); sumErr != nil || after != before {
		t.Fatalf("source changed: %v", sumErr)
	}
}
