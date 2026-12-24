//go:build integration

package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/skosovsky/memy"
)

func TestIntegrationWriterBusyCancellation(t *testing.T) {
	// Arrange: hold SQLite's writer lock directly, bypassing the host scope fence.
	path := filepath.Join(t.TempDir(), "busy.db")
	openWriter := func() *Store {
		s, err := Open(t.Context(), path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if closeErr := s.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})
		return s
	}
	first, second := openWriter(), openWriter()
	sc := memy.Scope{Tenant: "test", Namespace: "busy", Subject: "writer"}
	if _, err := second.db.ExecContext(t.Context(), "CREATE TEMP TABLE marker(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	held, err := first.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	// Act: cancel only after observing the second writer checked out in BeginTx.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	put := func(b memy.Bucket) error { _, putErr := b.Put("item", 0, []byte("discard")); return putErr }
	go func() { result <- second.Update(ctx, sc, put) }()
	for second.db.Stats().InUse == 0 {
		select {
		case early := <-result:
			t.Fatalf("writer returned before contention was observed: %v", early)
		case <-ctx.Done():
			t.Fatal("writer never entered SQLite")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	canceled := <-result
	if releaseErr := held.Rollback(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	// Assert: still the same single connection, and no canceled value before retry.
	if !errors.Is(canceled, context.Canceled) {
		t.Fatalf("cancel: %v", canceled)
	}
	assertWriterRecovery(t, second, sc)
}

func assertWriterRecovery(t *testing.T, s *Store, sc memy.Scope) {
	t.Helper()
	err := s.Update(t.Context(), sc, func(b memy.Bucket) error {
		v, readErr := b.Get("item")
		if readErr != nil {
			return readErr
		}
		if v.Version != 0 || len(v.Data) != 0 {
			return errors.New("canceled write visible")
		}
		_, putErr := b.Put("item", 0, []byte("retry"))
		return putErr
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, markerErr := s.db.ExecContext(t.Context(), "INSERT INTO temp.marker VALUES(1)"); markerErr != nil {
		t.Fatalf("writer replaced: %v", markerErr)
	}
	err = s.View(t.Context(), sc, func(b memy.Bucket) error {
		v, readErr := b.Get("item")
		if readErr != nil {
			return readErr
		}
		if v.Version != 1 || string(v.Data) != "retry" {
			return errors.New("missing retry")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
