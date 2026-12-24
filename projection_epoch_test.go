package memy_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/sqlite"
)

func TestInFlightProjectionPurgeAfterReintroduce(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, target := range []string{"pending", "visible", "cache"} {
			t.Run(backend+"/"+target, func(t *testing.T) { inFlightProjectionPurge(t, backend, target) })
		}
	}
}

func TestLimitedPurgeAllowsGuardedRestageOfIndependentPending(t *testing.T) {
	// Arrange: the selected revision and an independent revision are both pending.
	ctx := t.Context()
	f, index, cache := withSinks(t)
	selected, oldFence := staged(t, f, index, cache)
	p := f.propose(t, "independent-proposal", "independent fact", memy.Interval{})
	independent := f.commit(t, f.acceptedRequest(t, "independent-commit", "independent", 0, p, memy.Append))
	lineage := []memy.RevisionRef{{RecordID: independent.RecordID, Revision: independent.Revision}}
	candidate := memy.Candidate{RecordID: independent.RecordID, Revision: independent.Revision}
	err := f.engine.WithDerivedWrite(ctx, f.actor, oldFence, "assist", lineage, func(c context.Context) error {
		return index.Stage(c, oldFence, candidate)
	})
	if err != nil {
		t.Fatal(err)
	}

	// Act: revoke only the selected record, then restage the surviving revision.
	complete, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", memy.ForgetRequest{
		OperationID: "forget-selected", Selector: memy.Selector{Kind: memy.SelectRecord, ID: selected.RecordID},
		Reason: "limited revoke", PolicyVersion: "purge/v1",
	})
	if err != nil || complete.State != memy.PurgeComplete {
		t.Fatalf("purge=%+v err=%v", complete, err)
	}
	stale := index.Acknowledge(ctx, oldFence, independent.Visibility)
	fresh, err := f.engine.Fence(ctx, f.actor, f.scope, "assist")
	if err != nil {
		t.Fatal(err)
	}
	err = f.engine.WithDerivedWrite(ctx, f.actor, fresh, "assist", lineage, func(c context.Context) error {
		if stageErr := index.Stage(c, fresh, candidate); stageErr != nil {
			return stageErr
		}
		return index.Acknowledge(c, fresh, independent.Visibility)
	})
	if err != nil {
		t.Fatal(err)
	}

	// Assert: the new exact visibility token resolves without a pending result.
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result, err := index.Search(wait, f.scope, independent.RecordID, memy.SearchOptions{
		MaxCandidates: 5, Minimum: &independent.Visibility,
	})
	if err != nil || !errors.Is(stale, memy.ErrStaleInput) ||
		len(result.Candidates) != 1 || result.Candidates[0].RecordID != independent.RecordID {
		t.Fatalf("restaged=%+v err=%v stale=%v", result, err, stale)
	}
}

type projectionPurgeGate struct {
	memy.Sink

	pause auditPause
}

func (s *projectionPurgeGate) Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	if s.pause.calls.Add(1) == 1 {
		if err := s.pause.pause(ctx); err != nil {
			return memy.PurgeAck{}, err
		}
	}
	return s.Sink.Purge(ctx, batch)
}

func TestPausedReindexRejectsRevokedSourceAfterSQLiteReopen(t *testing.T) {
	// Arrange: snapshot the old revision and pause the reindex job before its guarded write.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "canonical.db")
	store, err := sqlite.Open(ctx, path, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f, index, cache := withSinksStore(t, store)
	f.config.Reintroduction = reference.ReintroductionFunc[principal](
		func(context.Context, principal, memy.Scope, memy.ReintroductionRequest) error { return nil },
	)
	f = reloadEngine(t, f)
	old, fence := staged(t, f, index, cache)
	if ackErr := index.Acknowledge(ctx, fence, old.Visibility); ackErr != nil {
		t.Fatal(ackErr)
	}
	ready := make(chan struct{})
	resume := make(chan fixture, 1)
	done := make(chan error, 1)
	effect := errors.New("stale reindex reached callback")
	go func() {
		close(ready)
		select {
		case reopened := <-resume:
			done <- reopened.engine.WithDerivedWrite(ctx, reopened.actor, fence, "assist",
				[]memy.RevisionRef{{RecordID: old.RecordID, Revision: old.Revision}},
				func(context.Context) error { return effect })
		case <-ctx.Done():
			done <- ctx.Err()
		}
	}()
	<-ready

	// Act: revoke the source, reopen canonical SQLite and resume the same operation.
	cache.FailPurge(memy.ErrUnavailable)
	req := memy.ForgetRequest{
		OperationID: "forget-source-reindex", Selector: memy.Selector{Kind: memy.SelectSource, ID: f.source.ID},
		Reason: "source withdrawn", PolicyVersion: "purge/v1",
	}
	pending, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
	if err != nil || pending.State != memy.PurgePending {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	f = reopenFixture(t, f, path)
	cache.FailPurge(nil)
	complete, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
	if err != nil || complete.State != memy.PurgeComplete || complete.Batch.Epoch != pending.Batch.Epoch {
		t.Fatalf("complete=%+v err=%v", complete, err)
	}
	resume <- f

	// Assert: the stale job was rejected before its callback; reopening cannot restore its copies.
	if reindexErr := <-done; !errors.Is(reindexErr, memy.ErrStaleInput) || errors.Is(reindexErr, effect) {
		t.Fatalf("paused reindex: %v", reindexErr)
	}
	assertNoRevokedProjection(ctx, t, f, index, cache, old)
	_, err = f.engine.Reintroduce(ctx, f.actor, f.scope, "assist", memy.ReintroductionRequest{
		OperationID: "reopen-source", Selector: req.Selector, ExpectedEpoch: complete.Batch.Epoch,
		PolicyVersion: "reopen/v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertOldFenceRejected(ctx, t, f, fence, old)
	assertNoRevokedProjection(ctx, t, f, index, cache, old)
}

func assertNoRevokedProjection(
	ctx context.Context, t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	old memy.CommitReceipt,
) {
	t.Helper()
	result, err := index.Search(ctx, f.scope, old.RecordID, memy.SearchOptions{MaxCandidates: 5})
	if err != nil || len(result.Candidates) != 0 || cache.Contains(f.scope, "summary-1") {
		t.Fatalf("revoked index=%+v err=%v summary=%v", result, err, cache.Contains(f.scope, "summary-1"))
	}
}

func inFlightProjectionPurge(t *testing.T, backend, target string) {
	t.Helper()
	// Arrange: hold the first invocation before it touches the chosen receiver.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f, index, cache := withSinksStore(t, raceStore(t, backend))
	gate := &projectionPurgeGate{
		Sink: index, pause: auditPause{started: make(chan struct{}), resume: make(chan struct{})},
	}
	f.config.Sinks = []memy.Sink{gate, cache}
	if target == "cache" {
		gate.Sink = cache
		f.config.Sinks = []memy.Sink{gate, index}
	}
	f.config.Reintroduction = reference.ReintroductionFunc[principal](
		func(context.Context, principal, memy.Scope, memy.ReintroductionRequest) error { return nil },
	)
	f = reloadEngine(t, f)
	resume := sync.OnceFunc(func() { close(gate.pause.resume) })
	defer resume()
	old, oldFence := staged(t, f, index, cache)
	if target != "pending" {
		if err := index.Acknowledge(ctx, oldFence, old.Visibility); err != nil {
			t.Fatal(err)
		}
	}
	foreign := memy.EpochFence{Scope: f.scope}
	foreign.Scope.Subject = "foreign"
	lineage := []memy.RevisionRef{{RecordID: old.RecordID, Revision: old.Revision}}
	if err := cache.Put(ctx, "summary-new", foreign, lineage, []byte("foreign copy")); err != nil {
		t.Fatal(err)
	}

	// Act: finish the same request, reopen the scope and create fresh copies.
	req := memy.ForgetRequest{
		OperationID: "forget-in-flight", Selector: memy.Selector{Kind: memy.SelectScope},
		Reason: "reset", PolicyVersion: "purge/v1",
	}
	done := make(chan purgeCall, 1)
	go func() {
		receipt, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
		done <- purgeCall{receipt, err}
	}()
	gate.pause.wait(ctx, t, done)
	completed, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
	if err != nil || completed.State != memy.PurgeComplete || completed.Batch.Epoch != 1 {
		t.Fatalf("completed=%+v err=%v", completed, err)
	}
	var fresh memy.EpochFence
	var record memy.CommitReceipt
	if target == "pending" {
		fresh, record = stageAfterReintroduction(ctx, t, f, index, cache, completed)
	} else {
		fresh, record = publishAfterReintroduction(ctx, t, f, index, cache, completed)
	}
	resume()

	// Assert: the delayed invocation applied and acknowledged its own batch.
	first := <-done
	if first.err != nil || first.receipt.State != memy.PurgeComplete || gate.pause.calls.Load() != 2 ||
		fresh.Epoch != 2 {
		t.Fatalf("late=%+v err=%v calls=%d epoch=%d", first.receipt, first.err, gate.pause.calls.Load(), fresh.Epoch)
	}
	if target == "pending" {
		if ackErr := index.Acknowledge(ctx, fresh, record.Visibility); ackErr != nil {
			t.Fatal(ackErr)
		}
	}
	assertFreshProjection(ctx, t, f, index, cache, record)
	current, getErr := f.engine.Get(ctx, f.actor, f.scope, record.RecordID, memy.ReadOptions{Purpose: "assist"})
	if getErr != nil || current.Revision != record.Revision || current.Payload.Value != "new fact" {
		t.Fatalf("new canonical record=%+v err=%v", current, getErr)
	}
	oldCopies, err := index.Search(ctx, f.scope, old.RecordID, memy.SearchOptions{MaxCandidates: 5})
	if err != nil || len(oldCopies.Candidates) != 0 || cache.Contains(f.scope, "summary-1") ||
		!cache.Contains(foreign.Scope, "summary-new") {
		t.Fatalf("old search=%+v err=%v, old cache=%v, foreign cache=%v", oldCopies, err,
			cache.Contains(f.scope, "summary-1"), cache.Contains(foreign.Scope, "summary-new"))
	}
}

func stageAfterReintroduction(
	ctx context.Context, t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	completed memy.PurgeReceipt,
) (memy.EpochFence, memy.CommitReceipt) {
	t.Helper()
	fresh, err := f.engine.Reintroduce(ctx, f.actor, f.scope, "assist", memy.ReintroductionRequest{
		OperationID: "reopen-pending", Selector: completed.Batch.Selector, ExpectedEpoch: completed.Batch.Epoch,
		PolicyVersion: "reopen/v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	p := f.propose(t, "new-proposal", "new fact", memy.Interval{})
	r := f.commit(t, f.acceptedRequest(t, "new-commit", "fresh", 0, p, memy.Append))
	lineage := []memy.RevisionRef{{RecordID: r.RecordID, Revision: r.Revision}}
	err = f.engine.WithDerivedWrite(ctx, f.actor, fresh, "assist", lineage, func(c context.Context) error {
		if stageErr := index.Stage(
			c,
			fresh,
			memy.Candidate{RecordID: r.RecordID, Revision: r.Revision},
		); stageErr != nil {
			return stageErr
		}
		return cache.Put(c, "summary-new", fresh, lineage, []byte("new fact"))
	})
	if err != nil {
		t.Fatal(err)
	}
	return fresh, r
}
