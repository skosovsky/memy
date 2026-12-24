package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/skosovsky/memy"
)

func TestRefuseUnresolvedSnapshot(t *testing.T) {
	// Arrange
	dst := filepath.Join(t.TempDir(), "existing")
	if err := os.WriteFile(dst, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := migrate(context.Background(), "unknown", dst, approval{}, nil)
	// Assert
	data, readErr := os.ReadFile(dst)
	if !errors.Is(err, memy.ErrInvalid) || readErr != nil || string(data) != "unrelated" {
		t.Fatalf("migration=%v read=%v", err, readErr)
	}
}
