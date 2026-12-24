package checkpoint_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/conformance"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
)

func TestCheckpointKeyPreservesValidIdentifierText(t *testing.T) {
	valid := checkpoint.Artifact{
		Scope:   memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"},
		Handle:  "note\uFFFD",
		Lineage: []memy.RevisionRef{{RecordID: "approved", Revision: 1}},
	}
	invalid := valid
	invalid.Handle = "note" + string([]byte{0xff})

	key, err := checkpoint.Key(valid)
	_, invalidErr := checkpoint.Key(invalid)

	if err != nil || key == "" || !errors.Is(invalidErr, memy.ErrInvalid) {
		t.Fatalf("valid key=%q err=%v invalidErr=%v", key, err, invalidErr)
	}
}

func TestCheckpointDoesNotLoadUnversionedCopy(t *testing.T) {
	// Arrange: a file with the known artifact identity and no write-epoch column.
	ctx := t.Context()
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"}
	path := filepath.Join(t.TempDir(), "unversioned.db")
	ref := memy.RevisionRef{RecordID: "approved", Revision: 1}
	key, err := checkpoint.Key(checkpoint.Artifact{Scope: scope, Handle: "old", Lineage: []memy.RevisionRef{ref}})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TABLE artifacts (
scope TEXT NOT NULL,key TEXT NOT NULL,handle TEXT NOT NULL,data BLOB NOT NULL,PRIMARY KEY(scope,key));
CREATE TABLE lineage (scope TEXT NOT NULL,key TEXT NOT NULL,record TEXT NOT NULL,revision INTEGER NOT NULL);`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(
		ctx,
		"INSERT INTO artifacts VALUES(?,?,?,?)",
		scope.Key(),
		key,
		"old",
		[]byte("old bytes"),
	); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(
		ctx,
		"INSERT INTO lineage VALUES(?,?,?,?)",
		scope.Key(),
		key,
		ref.RecordID,
		ref.Revision,
	); err != nil {
		t.Fatal(err)
	}
	store, err := checkpoint.Open(ctx, path, "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Act and assert: a structurally valid key and lineage cannot qualify unknown bytes for reading.
	loaded, err := store.Load(ctx, scope, key)
	if err == nil || len(loaded.Data) != 0 {
		t.Fatalf("unversioned checkpoint loaded: %q err=%v", loaded.Data, err)
	}
}

func TestPurgeAllDependentCopiesAndLateOldScopeBatch(t *testing.T) {
	// Arrange: multiple managed copies with full reverse lineage in a real database.
	path := filepath.Join(t.TempDir(), "checkpoints.db")
	s, err := checkpoint.Open(t.Context(), path, "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	sc := memy.Scope{Tenant: "tenant", Namespace: "knowledge", Subject: "user"}
	old := memy.EpochFence{Scope: sc, Epoch: 0}
	keys := []string{}
	for _, handle := range []string{"conversation", "checkpoint", "cache"} {
		key, putErr := s.Put(
			t.Context(),
			old,
			checkpoint.Artifact{
				Scope:   sc,
				Handle:  handle,
				Lineage: []memy.RevisionRef{{RecordID: "a", Revision: 1}, {RecordID: "b", Revision: 1}},
				Data:    []byte(handle),
			},
		)
		if putErr != nil {
			t.Fatal(putErr)
		}
		keys = append(keys, key)
	}
	batch := memy.PurgeBatch{
		OperationID: "revoke-a",
		Scope:       sc,
		Epoch:       1,
		Selector:    memy.Selector{Kind: memy.SelectRecord, ID: "a"},
		Records:     []string{"a"},
		Chunk:       1,
	}
	// Act: purge all copies, then reopen the backend.
	if _, err = s.Purge(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := checkpoint.Open(t.Context(), path, "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	// Assert: neither durable payload nor its reverse-index entries can be served.
	for _, key := range keys {
		if _, err = reopened.Load(t.Context(), sc, key); !errors.Is(err, memy.ErrNotFound) {
			t.Fatalf("copy=%s err=%v", key, err)
		}
	}
	// A late retry of an older scope purge must not delete newly fenced knowledge.
	current := memy.EpochFence{Scope: sc, Epoch: 2}
	key, err := reopened.Put(
		t.Context(),
		current,
		checkpoint.Artifact{
			Scope:   sc,
			Handle:  "new",
			Lineage: []memy.RevisionRef{{RecordID: "new", Revision: 1}},
			Data:    []byte("new"),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	batch.Selector = memy.Selector{Kind: memy.SelectScope}
	batch.Records = nil
	if _, err = reopened.Purge(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.Load(t.Context(), sc, key); err != nil {
		t.Fatalf("old purge deleted newer artifact: %v", err)
	}
	if _, err = reopened.Put(
		t.Context(),
		old,
		checkpoint.Artifact{
			Scope:   sc,
			Handle:  "old",
			Lineage: []memy.RevisionRef{{RecordID: "a", Revision: 1}},
			Data:    []byte("old"),
		},
	); !errors.Is(
		err,
		memy.ErrStaleInput,
	) {
		t.Fatalf("old write err=%v", err)
	}
}

func TestCheckpointSinkConformance(t *testing.T) {
	conformance.SinkSuite(t, func(t *testing.T) conformance.SinkFixture {
		s, err := checkpoint.Open(t.Context(), filepath.Join(t.TempDir(), "sink.db"), "checkpoint")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return conformance.SinkFixture{
			Adapter: s,
			Seed: func(ctx context.Context, handle string, sc memy.Scope, ref memy.RevisionRef) error {
				_, err := s.Put(
					ctx,
					memy.EpochFence{Scope: sc, Epoch: 0},
					checkpoint.Artifact{
						Scope:   sc,
						Handle:  handle,
						Lineage: []memy.RevisionRef{ref},
						Data:    []byte(handle),
					},
				)
				return err
			},
			Contains: func(ctx context.Context, handle string, sc memy.Scope, ref memy.RevisionRef) (bool, error) {
				key, err := checkpoint.Key(
					checkpoint.Artifact{Scope: sc, Handle: handle, Lineage: []memy.RevisionRef{ref}},
				)
				if err != nil {
					return false, err
				}
				_, err = s.Load(ctx, sc, key)
				if errors.Is(err, memy.ErrNotFound) {
					return false, nil
				}
				return err == nil, err
			},
			Fail: s.FailPurge,
		}
	})
}

func TestCheckpointIdenticalRewriteAdvancesGeneration(t *testing.T) {
	// Arrange: a checkpoint survives the first chunk of a limited revocation.
	ctx := t.Context()
	store, err := checkpoint.Open(ctx, filepath.Join(t.TempDir(), "rewrite.db"), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"}
	artifact := checkpoint.Artifact{
		Scope: scope, Handle: "same", Data: []byte("approved"),
		Lineage: []memy.RevisionRef{{RecordID: "surviving", Revision: 1}},
	}
	key, err := store.Put(ctx, memy.EpochFence{Scope: scope}, artifact)
	if err != nil {
		t.Fatal(err)
	}
	batch := memy.PurgeBatch{
		OperationID: "forget-source", Scope: scope, Epoch: 1, Chunk: 1,
		Selector: memy.Selector{Kind: memy.SelectSource, ID: "withdrawn"}, Records: []string{"removed"},
	}
	if _, err = store.Purge(ctx, batch); err != nil {
		t.Fatal(err)
	}

	// Act: receive an unchanged rewrite under the new fence and then an old batch.
	rewritten, err := store.Put(ctx, memy.EpochFence{Scope: scope, Epoch: 1}, artifact)
	if err != nil || rewritten != key {
		t.Fatalf("rewrite=%s want=%s err=%v", rewritten, key, err)
	}
	batch.Chunk, batch.Records = 2, []string{"surviving"}
	if _, err = store.Purge(ctx, batch); err != nil {
		t.Fatal(err)
	}

	// Assert: an equal-epoch deletion leaves the rewritten copy intact.
	if loaded, loadErr := store.Load(ctx, scope, key); loadErr != nil || string(loaded.Data) != "approved" {
		t.Fatalf("rewritten checkpoint: %q err=%v", loaded.Data, loadErr)
	}
}

func TestCheckpointRejectsBatchWithoutChunk(t *testing.T) {
	// Arrange: the scope has an initial copy and a batch with no assigned chunk.
	ctx := t.Context()
	store, err := checkpoint.Open(ctx, filepath.Join(t.TempDir(), "chunk.db"), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"}
	key, err := store.Put(ctx, memy.EpochFence{Scope: scope}, checkpoint.Artifact{
		Scope: scope, Handle: "copy", Data: []byte("value"),
		Lineage: []memy.RevisionRef{{RecordID: "record", Revision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Act: the receiver is asked to acknowledge a batch outside the delivery contract.
	ack, purgeErr := store.Purge(ctx, memy.PurgeBatch{
		OperationID: "forget", Scope: scope, Selector: memy.Selector{Kind: memy.SelectScope}, Epoch: 1,
	})

	// Assert: validation produces neither an acknowledgement nor a deletion.
	if !errors.Is(purgeErr, memy.ErrInvalid) || ack != (memy.PurgeAck{}) {
		t.Fatalf("ack=%+v err=%v", ack, purgeErr)
	}
	if _, err = store.Load(ctx, scope, key); err != nil {
		t.Fatalf("checkpoint missing: %v", err)
	}
}

func TestCheckpointReorderedChunkReceipts(t *testing.T) {
	// Arrange
	ctx := t.Context()
	store, err := checkpoint.Open(ctx, filepath.Join(t.TempDir(), "delivery.db"), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"}
	keys := make(map[string]string)
	for _, id := range []string{"a", "b"} {
		keys[id], err = store.Put(ctx, memy.EpochFence{Scope: scope}, checkpoint.Artifact{
			Scope: scope, Handle: id, Data: []byte(id),
			Lineage: []memy.RevisionRef{{RecordID: id, Revision: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	batch := memy.PurgeBatch{
		Scope: scope, OperationID: "forget", Epoch: 1,
		Selector: memy.Selector{Kind: memy.SelectSource, ID: "source"},
	}

	for _, chunk := range []uint64{2, 2, 1} {
		// Act
		batch.Chunk = chunk
		batch.Records = []string{[]string{"a", "b"}[chunk-1]}
		ack, purgeErr := store.Purge(ctx, batch)

		// Assert
		want := memy.PurgeAck{Sink: store.Name(), OperationID: "forget", Epoch: 1, Chunk: chunk}
		if purgeErr != nil || ack != want {
			t.Fatalf("chunk %d ack=%+v err=%v", chunk, ack, purgeErr)
		}
		for id, key := range keys {
			got, loadErr := store.Load(ctx, scope, key)
			if chunk == 2 && id == "a" {
				if loadErr != nil || string(got.Data) != id {
					t.Fatalf("unapplied chunk lost %s: %v", id, loadErr)
				}
			} else if !errors.Is(loadErr, memy.ErrNotFound) {
				t.Fatalf("chunk %d record %s: %v", chunk, id, loadErr)
			}
		}
	}
}

func TestCheckpointRejectsInvalidNameBeforeOpen(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "invalid.db")

	// Act
	store, err := checkpoint.Open(t.Context(), path, "\xff")

	// Assert
	if store != nil {
		_ = store.Close()
		t.Error("opened checkpoint with invalid identity")
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) || !errors.Is(err, memy.ErrInvalid) {
		t.Fatalf("open=%v stat=%v", err, statErr)
	}
}
