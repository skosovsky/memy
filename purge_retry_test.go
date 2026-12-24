package memy_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

// The first acknowledgement pauses after this empty sink completes its work.
// Retries of the same request are safe and can proceed concurrently.
type auditPause struct {
	started, resume chan struct{}
	calls           atomic.Int32
	afterSave       *atomic.Bool
}

func (*auditPause) Name() string { return "ack/v1" }
func (s *auditPause) Purge(ctx context.Context, b memy.PurgeBatch) (memy.PurgeAck, error) {
	if s.calls.Add(1) == 1 {
		if s.afterSave != nil {
			s.afterSave.Store(true)
		} else if err := s.pause(ctx); err != nil {
			return memy.PurgeAck{}, err
		}
	}
	return memy.PurgeAck{Sink: s.Name(), OperationID: b.OperationID, Epoch: b.Epoch, Chunk: b.Chunk}, nil
}

func (s *auditPause) pause(ctx context.Context) error {
	close(s.started)
	select {
	case <-s.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type auditPauseStore struct {
	memy.Store

	gate *auditPause
}

func (s *auditPauseStore) Update(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	if err := s.Store.Update(ctx, scope, fn); err != nil {
		return err
	}
	if s.gate.afterSave.CompareAndSwap(true, false) {
		return s.gate.pause(ctx)
	}
	return nil
}

func TestAuditLateForget(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend+"/reply", func(t *testing.T) { auditLateForget(t, backend, false) })
		t.Run(backend+"/after-save", func(t *testing.T) { auditLateForget(t, backend, true) })
	}
}

type purgeCall struct {
	receipt memy.PurgeReceipt
	err     error
}

func (s *auditPause) wait(ctx context.Context, t *testing.T, done <-chan purgeCall) {
	t.Helper()
	select {
	case <-s.started:
	case early := <-done:
		t.Fatalf("ended before callback: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func auditLateForget(t *testing.T, backend string, afterSave bool) {
	t.Helper()
	// Arrange. Use the stock managed index and projection sink, plus a delayed acknowledgement.
	gate := &auditPause{started: make(chan struct{}), resume: make(chan struct{})}
	store := raceStore(t, backend)
	if afterSave {
		gate.afterSave = new(atomic.Bool)
		store = &auditPauseStore{Store: store, gate: gate}
	}
	f, index, cache := withSinksStore(t, store)
	resume := sync.OnceFunc(func() { close(gate.resume) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	defer resume()
	idx, copySink := &countPurge{Sink: index}, &countPurge{Sink: cache}
	f.config.Sinks = []memy.Sink{gate, idx, copySink}
	f.config.Reintroduction = reference.ReintroductionFunc[principal](
		func(context.Context, principal, memy.Scope, memy.ReintroductionRequest) error { return nil },
	)
	f = reloadEngine(t, f)
	old, oldFence := staged(t, f, index, cache)
	if err := index.Acknowledge(ctx, oldFence, old.Visibility); err != nil {
		t.Fatal(err)
	}
	req := memy.ForgetRequest{
		OperationID:   "forget",
		Selector:      memy.Selector{Kind: memy.SelectScope},
		Reason:        "reset",
		PolicyVersion: "purge/v1",
	}
	done := make(chan purgeCall, 1)
	go func() { r, e := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req); done <- purgeCall{r, e} }()
	gate.wait(ctx, t, done)
	// Act. A concurrent retry finishes the same purge. Reopen with explicit host approval and a new ID.
	completed, err := fullForget(ctx, f.engine, f.actor, f.scope, "assist", req)
	if err != nil || completed.State != memy.PurgeComplete || cache.Contains(f.scope, "summary-1") {
		t.Fatalf("purge=%+v err=%v", completed, err)
	}
	assertOldFenceRejected(ctx, t, f, oldFence, old)
	fresh, committed := publishAfterReintroduction(ctx, t, f, index, cache, completed)
	assertFreshProjection(ctx, t, f, index, cache, committed)
	resume()
	first := <-done
	if completed.Batch.Epoch != 1 || fresh.Epoch != 2 || idx.calls.Load() != 1 || copySink.calls.Load() != 1 {
		t.Errorf(
			"epochs %d/%d, calls %d/%d",
			completed.Batch.Epoch,
			fresh.Epoch,
			idx.calls.Load(),
			copySink.calls.Load(),
		)
	}
	// Assert. The old callback returns the completed receipt without changing the new state.
	if first.err != nil || first.receipt.State != memy.PurgeComplete {
		t.Fatalf("late callback: receipt=%+v err=%v", first.receipt, first.err)
	}
	current, err := f.engine.Get(ctx, f.actor, f.scope, "fresh", memy.ReadOptions{Purpose: "assist"})
	if err != nil || current.Payload.Value != "new fact" {
		t.Fatalf("new canonical fact: record=%+v err=%v", current, err)
	}
	assertFreshProjection(ctx, t, f, index, cache, committed)
}

func assertOldFenceRejected(
	ctx context.Context,
	t *testing.T,
	f fixture,
	oldFence memy.EpochFence,
	old memy.CommitReceipt,
) {
	t.Helper()
	oldWrite := false
	lateErr := f.engine.WithDerivedWrite(
		ctx,
		f.actor,
		oldFence,
		"assist",
		[]memy.RevisionRef{{RecordID: old.RecordID, Revision: old.Revision}},
		func(context.Context) error { oldWrite = true; return nil },
	)
	if !errors.Is(lateErr, memy.ErrStaleInput) || oldWrite {
		t.Fatalf("old write=%v err=%v", oldWrite, lateErr)
	}
}

func publishAfterReintroduction(
	ctx context.Context, t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	completed memy.PurgeReceipt,
) (memy.EpochFence, memy.CommitReceipt) {
	t.Helper()
	fresh, err := f.engine.Reintroduce(
		ctx,
		f.actor,
		f.scope,
		"assist",
		memy.ReintroductionRequest{
			OperationID:   "reopen",
			Selector:      completed.Batch.Selector,
			ExpectedEpoch: completed.Batch.Epoch,
			PolicyVersion: "reopen/v1",
		},
	)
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
		if ackErr := index.Acknowledge(c, fresh, r.Visibility); ackErr != nil {
			return ackErr
		}
		return cache.Put(c, "summary-new", fresh, lineage, []byte("new fact"))
	})
	if err != nil {
		t.Fatal(err)
	}
	return fresh, r
}

func assertFreshProjection(
	ctx context.Context, t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	r memy.CommitReceipt,
) {
	t.Helper()
	got, e := memy.Recall(
		ctx,
		f.engine,
		f.actor,
		f.scope,
		"fresh",
		index,
		memy.ScoreRanker[preference, sourceRef]{},
		memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: "assist"},
			Search: memy.SearchOptions{MaxCandidates: 5},
			Limit:  5,
		},
	)
	if e != nil {
		t.Fatal(e)
	}
	if len(got.Records) != 1 || !cache.Contains(f.scope, "summary-new") {
		t.Fatalf("new recall records=%d summary=%v", len(got.Records), cache.Contains(f.scope, "summary-new"))
	}
	record := got.Records[0].Record
	if record.Payload.Value != "new fact" || record.ID != r.RecordID || record.Revision != r.Revision {
		t.Fatalf("unexpected new recall record: %+v", record)
	}
}

type countPurge struct {
	memy.Sink

	calls atomic.Int32
}

func (s *countPurge) Purge(ctx context.Context, b memy.PurgeBatch) (memy.PurgeAck, error) {
	s.calls.Add(1)
	return s.Sink.Purge(ctx, b)
}

func TestConcurrentPurgeProgress(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"partial", "advanced", "canonical"} {
			t.Run(backend+"/"+mode, func(t *testing.T) { concurrentPurgeProgress(t, backend, mode) })
		}
	}
}

func concurrentPurgeProgress(t *testing.T, backend, mode string) {
	t.Helper()
	// Arrange a pending chunk with no callbacks dispatched yet.
	f, index, cache := withSinksStore(t, raceStore(t, backend))
	gate := &auditPause{started: make(chan struct{}), resume: make(chan struct{})}
	idx, copySink := &countPurge{Sink: index}, &countPurge{Sink: cache}
	f.config.Sinks = []memy.Sink{gate, idx, copySink}
	f = reloadEngine(t, f)
	seedCostCorpus(t, f, 5)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	req := memy.ForgetRequest{
		OperationID:   "retry",
		Selector:      memy.Selector{Kind: memy.SelectScope},
		Reason:        "erase",
		PolicyVersion: "p1",
		MaxBytes:      1 << 20,
	}
	step := func(limit int) (memy.PurgeReceipt, error) {
		page := req
		page.Limit = limit
		return f.engine.Forget(ctx, f.actor, f.scope, "assist", page)
	}
	advance := func(limit int) memy.PurgeReceipt {
		r, err := step(limit)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	pending := func() memy.PurgeReceipt {
		for {
			r := advance(1)
			if r.State == memy.PurgePending {
				return r
			}
			if r.State != memy.RevocationCommitted {
				t.Fatalf("unexpected stage %+v", r)
			}
		}
	}
	before := pending()
	done := make(chan purgeCall, 1)
	go func() { r, err := step(3); done <- purgeCall{r, err} }()
	gate.wait(ctx, t, done)
	retryPurgeChunk(t, mode, before.Batch.Chunk, advance, pending)
	resume()
	got := <-done
	// Assert only the outstanding member of the original chunk can be called.
	if got.err != nil || idx.calls.Load() != 1 || copySink.calls.Load() != 1 {
		t.Fatalf("calls %d/%d result %+v", idx.calls.Load(), copySink.calls.Load(), got)
	}
	if mode == "advanced" {
		for _, s := range got.receipt.Sinks {
			if s.Acknowledged {
				t.Fatalf("ack leaked %+v", got.receipt)
			}
		}
	} else if got.receipt.State != memy.RevocationCommitted {
		t.Fatalf("expected canonical traversal %+v", got.receipt)
	}
}

func retryPurgeChunk(
	t *testing.T, mode string, chunk uint64, advance func(int) memy.PurgeReceipt, pending func() memy.PurgeReceipt,
) {
	t.Helper()
	// Act. The retry either leaves one participant or finishes the original chunk.
	if mode == "partial" {
		r := advance(2)
		if !r.Sinks[1].Acknowledged || r.Sinks[2].Acknowledged {
			t.Fatalf("partial %+v", r)
		}
	} else {
		if r := advance(3); r.State != memy.RevocationCommitted {
			t.Fatalf("expected traversal %+v", r)
		}
		if mode == "advanced" && pending().Batch.Chunk <= chunk {
			t.Fatal("chunk did not advance")
		}
	}
}

type lostPurgeReply struct {
	memy.Sink

	calls int
}

func TestForgetPreservesRevocationWhenPageExceedsBudget(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			// Arrange: install the revocation before traversing a page that exceeds MaxBytes.
			f := newFixture(t, raceStore(t, backend))
			seedCostCorpus(t, f, 1)
			req := memy.ForgetRequest{
				OperationID:   "forget-budget",
				Selector:      memy.Selector{Kind: memy.SelectScope},
				Reason:        "erase",
				PolicyVersion: "v1",
				Limit:         256,
				MaxBytes:      1,
			}

			// Act.
			partial, err := f.engine.Forget(t.Context(), f.actor, f.scope, "assist", req)

			// Assert.
			if !errors.Is(err, memy.ErrBudget) || partial.State != memy.RevocationCommitted ||
				partial.Batch.OperationID != req.OperationID || partial.Batch.Epoch != 1 {
				t.Fatalf("partial=%+v err=%v", partial, err)
			}
			req.MaxBytes = 1 << 20
			complete, err := fullForget(t.Context(), f.engine, f.actor, f.scope, "assist", req)
			if err != nil || complete.State != memy.PurgeComplete || complete.Batch.Epoch != partial.Batch.Epoch {
				t.Fatalf("complete=%+v err=%v", complete, err)
			}
		})
	}
}

func (s *lostPurgeReply) Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	ack, err := s.Sink.Purge(ctx, batch)
	s.calls++
	if s.calls == 1 && err == nil {
		return memy.PurgeAck{}, memy.ErrUnavailable
	}
	return ack, err
}

func TestForgetLostPurgeReply(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			// Arrange. The summary is deleted before the first reply is lost.
			f, index, cache := withSinksStore(t, raceStore(t, backend))
			idx := &countPurge{Sink: index}
			lost := &lostPurgeReply{Sink: cache}
			f.config.Sinks = []memy.Sink{idx, lost}
			f = reloadEngine(t, f)
			staged(t, f, index, cache)
			req := memy.ForgetRequest{
				OperationID:   "lost",
				Selector:      memy.Selector{Kind: memy.SelectScope},
				Reason:        "erase",
				PolicyVersion: "v1",
			}

			// Act. Only a second, confirmed delivery can release the fence.
			pending, err := fullForget(t.Context(), f.engine, f.actor, f.scope, "assist", req)
			removed := !cache.Contains(f.scope, "summary-1")
			_, blocked := f.engine.Fence(t.Context(), f.actor, f.scope, "assist")
			complete, retryErr := fullForget(t.Context(), f.engine, f.actor, f.scope, "assist", req)

			// Assert.
			if err != nil || !removed || !errors.Is(blocked, memy.ErrMaintenance) ||
				pending.State != memy.PurgePending ||
				!pending.Sinks[0].Acknowledged ||
				pending.Sinks[1].Acknowledged {
				t.Fatalf("pending=%+v err=%v removed=%v fence=%v", pending, err, removed, blocked)
			}
			if retryErr != nil || complete.State != memy.PurgeComplete ||
				complete.Batch.Chunk != pending.Batch.Chunk || idx.calls.Load() != 1 || lost.calls != 2 {
				t.Fatalf(
					"pending=%+v err=%v blocked=%v complete=%+v retry=%v calls=%d/%d",
					pending,
					err,
					blocked,
					complete,
					retryErr,
					idx.calls.Load(),
					lost.calls,
				)
			}
		})
	}
}
