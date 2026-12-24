//go:build integration

package host_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/examples/managed-projections/host"
)

func backupDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxIdleConns(0)
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	return db
}

func onlineCopy(t *testing.T, from, to string) {
	t.Helper()
	if err := copySnapshot(t.Context(), backupDB(t, from), backupDB(t, to)); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationBackupDestinationFailure(t *testing.T) {
	// Arrange: SQLite cannot create the destination's parent directory.
	dir := t.TempDir()
	src := backupDB(t, filepath.Join(dir, "source.db"))
	dst := backupDB(t, filepath.Join(dir, "missing", "backup.db"))
	// Act.
	err := copySnapshot(t.Context(), src, dst)
	// Assert.
	if err == nil || src.Stats().OpenConnections != 0 || dst.Stats().OpenConnections != 0 {
		t.Fatalf("backup: %v, source=%+v destination=%+v", err, src.Stats(), dst.Stats())
	}
}

func copySnapshot(ctx context.Context, source, destination *sql.DB) (result error) {
	src, err := source.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, src.Close()) }()
	dst, err := destination.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, dst.Close()) }()
	return src.Raw(func(a any) error {
		return dst.Raw(func(b any) error {
			job, backupErr := b.(*sqlite3.SQLiteConn).Backup("main", a.(*sqlite3.SQLiteConn), "main")
			if backupErr != nil {
				return backupErr
			}
			done, stepErr := job.Step(-1)
			finishErr := job.Finish()
			if !done {
				return errors.Join(stepErr, finishErr, errors.New("incomplete backup"))
			}
			return errors.Join(stepErr, finishErr)
		})
	})
}

func revocation(ctx context.Context, s *host.Session, request memy.ForgetRequest) error {
	for range 16 {
		receipt, err := s.Engine.Forget(ctx, "reader", scope(), host.Purpose, request)
		if err != nil {
			return err
		}
		if receipt.State == memy.PurgeComplete {
			return nil
		}
	}
	return errors.New("incomplete replay")
}

func restoreGate(ctx context.Context, s *host.Session, ledger []memy.ForgetRequest) (*host.Session, error) {
	if ledger == nil {
		return nil, errors.New("unknown revocations")
	}
	for _, request := range ledger {
		if err := revocation(ctx, s, request); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func probePage(t *testing.T, s *host.Session, cursor string, expected string) string {
	t.Helper()
	var page memy.ScanPage
	err := s.Canonical.View(t.Context(), scope(), func(b memy.Bucket) error {
		var err error
		page, err = b.Scan(memy.ScanOptions{Prefix: "probe/", Cursor: cursor, Limit: 1, MaxBytes: 1024})
		return err
	})
	if expected == "" {
		if !errors.Is(err, memy.ErrStaleCursor) {
			t.Fatalf("foreign cursor: %v", err)
		}
		return ""
	}
	if err != nil || len(page.Entries) != 1 || page.Entries[0].Key != expected ||
		page.Complete != (expected == "probe/b") ||
		page.Complete != (page.Cursor == "") {
		t.Fatalf("page %+v: %v", page, err)
	}
	return page.Cursor
}

func TestIntegrationWALRestore(t *testing.T) {
	// Arrange a committed revision that cannot have reached the main file.
	dir := t.TempDir()
	live := openSession(t, dir)
	path := filepath.Join(dir, "canonical.db")
	mainFile := func() []byte {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := mainFile()
	ref := seed(t, live, scope(), "wal")
	err := live.Canonical.Update(t.Context(), scope(), func(b memy.Bucket) error {
		for _, key := range []string{"probe/a", "probe/b"} {
			if _, err := b.Put(key, 0, []byte("ok")); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	old := probePage(t, live, "", "probe/a")
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() <= 32 || !bytes.Equal(before, mainFile()) {
		t.Fatalf("WAL precondition: %v", err)
	}
	// Act: snapshot first. The external ledger changes after the snapshot.
	snapshot := filepath.Join(dir, "backup.db")
	onlineCopy(t, path, snapshot)
	request := memy.ForgetRequest{
		OperationID:   "withdraw",
		Selector:      memy.Selector{Kind: memy.SelectSource, ID: "source"},
		PolicyVersion: "delete",
		Reason:        "withdrawn",
		Limit:         256,
		MaxBytes:      64 << 20,
	}
	if err := revocation(t.Context(), live, request); err != nil {
		t.Fatal(err)
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	restoredDir := t.TempDir()
	onlineCopy(t, snapshot, filepath.Join(restoredDir, "canonical.db"))
	recovered := openSession(t, restoredDir)
	if err := recovered.Provision(scope()); err != nil {
		t.Fatal(err)
	}
	// Assert using a private maintenance handle before exposing reads.
	checkRestore(t, recovered, ref, old, request)
}

func checkRestore(t *testing.T, s *host.Session, ref memy.RevisionRef, old string, request memy.ForgetRequest) {
	t.Helper()
	opts := memy.ReadOptions{Purpose: host.Purpose, IncludeUnknown: true}
	record, err := s.Engine.Get(t.Context(), "reader", scope(), ref.RecordID, opts)
	if err != nil || record.Revision != ref.Revision || record.Payload != "canonical wal" {
		t.Fatalf("backup revision: %+v %v", record, err)
	}
	probePage(t, s, old, "")
	for _, ledger := range [][]memy.ForgetRequest{nil, {{}}} {
		if exposed, gateErr := restoreGate(t.Context(), s, ledger); gateErr == nil || exposed != nil {
			t.Fatal("unsafe restore")
		}
	}
	ready, err := restoreGate(t.Context(), s, []memy.ForgetRequest{request})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ready.Engine.Get(
		t.Context(),
		"reader",
		scope(),
		ref.RecordID,
		opts,
	); !errors.Is(
		err,
		memy.ErrNotFound,
	) {
		t.Fatalf("revoked read: %v", err)
	}
	probePage(t, ready, probePage(t, ready, "", "probe/a"), "probe/b")
}
