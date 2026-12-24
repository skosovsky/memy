//go:build e2e

package memy_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/reference"
)

type delayedCheckpoint struct {
	checkpoint.Remote

	calls atomic.Int32
}

func (s *delayedCheckpoint) Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	remote := s.Remote
	if s.calls.Add(1) == 1 {
		remote.Endpoint += "/delayed"
	}
	return remote.Purge(ctx, batch)
}

func TestE2ECheckpointInFlightPurgeAfterReintroduce(t *testing.T) {
	// Arrange: hold the actual incoming HTTP request before the SQLite transaction.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, err := checkpoint.Open(ctx, filepath.Join(t.TempDir(), "copy.db"), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	gate := &auditPause{started: make(chan struct{}), resume: make(chan struct{})}
	const token = "local-test-host"
	handler := checkpoint.Handler(store, token)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/delayed" && gate.pause(r.Context()) != nil {
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	remote := &delayedCheckpoint{}
	remote.Remote = checkpoint.Remote{
		Endpoint: server.URL,
		Token:    token,
		Identity: "checkpoint",
		Client:   server.Client(),
	}
	f, index, cache := withSinksStore(t, raceStore(t, "sqlite"))
	f.config.Sinks = []memy.Sink{remote}
	f.config.Reintroduction = reference.ReintroductionFunc[principal](
		func(context.Context, principal, memy.Scope, memy.ReintroductionRequest) error { return nil },
	)
	f = reloadEngine(t, f)
	old, oldFence := staged(t, f, index, cache)
	oldKey := putRemoteCheckpoint(ctx, t, f, remote.Remote, oldFence, old, "old fact")
	foreign := memy.Scope{Tenant: "other", Namespace: f.scope.Namespace, Subject: f.scope.Subject}
	foreignKey, err := remote.Put(ctx, memy.EpochFence{Scope: foreign}, checkpoint.Artifact{
		Scope: foreign, Handle: "same-handle", Data: []byte("foreign fact"),
		Lineage: []memy.RevisionRef{{RecordID: old.RecordID, Revision: old.Revision}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Act: finish the concurrent retry, reopen the scope and write a new checkpoint.
	req := memy.ForgetRequest{
		OperationID: "forget-tcp", Selector: memy.Selector{Kind: memy.SelectScope},
		Reason: "reset", PolicyVersion: "purge/v1",
	}
	done := make(chan purgeCall, 1)
	go func() {
		receipt, purgeErr := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
		done <- purgeCall{receipt, purgeErr}
	}()
	gate.wait(ctx, t, done)
	completed, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
	if err != nil || completed.State != memy.PurgeComplete {
		t.Fatalf("completed=%+v err=%v", completed, err)
	}
	fresh, record := publishAfterReintroduction(ctx, t, f, index, cache, completed)
	newKey := putRemoteCheckpoint(ctx, t, f, remote.Remote, fresh, record, "new fact")
	resume()

	// Assert: both calls completed, the old key is absent and the new bytes survived.
	first := <-done
	if first.err != nil || first.receipt.State != memy.PurgeComplete || remote.calls.Load() != 2 {
		t.Fatalf("late=%+v err=%v calls=%d", first.receipt, first.err, remote.calls.Load())
	}
	if _, loadErr := remote.Load(ctx, f.scope, oldKey); !errors.Is(loadErr, memy.ErrNotFound) {
		t.Fatalf("old checkpoint load: %v", loadErr)
	}
	loaded, err := remote.Load(ctx, f.scope, newKey)
	if err != nil || string(loaded.Data) != "new fact" {
		t.Fatalf("new checkpoint: data=%q err=%v", loaded.Data, err)
	}
	foreignCopy, err := remote.Load(ctx, foreign, foreignKey)
	if err != nil || string(foreignCopy.Data) != "foreign fact" {
		t.Fatalf("foreign checkpoint: data=%q err=%v", foreignCopy.Data, err)
	}
}

func putRemoteCheckpoint(
	ctx context.Context,
	t *testing.T,
	f fixture,
	remote checkpoint.Remote,
	fence memy.EpochFence,
	record memy.CommitReceipt,
	data string,
) string {
	t.Helper()
	var key string
	lineage := []memy.RevisionRef{{RecordID: record.RecordID, Revision: record.Revision}}
	err := f.engine.WithDerivedWrite(ctx, f.actor, fence, "assist", lineage, func(c context.Context) error {
		var putErr error
		key, putErr = remote.Put(c, fence, checkpoint.Artifact{
			Scope: fence.Scope, Handle: "same-handle", Data: []byte(data), Lineage: lineage,
		})
		return putErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return key
}
