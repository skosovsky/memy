package memy_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skosovsky/memy"
)

type cancelAfterLateReplyStore struct {
	memy.Store

	arm    atomic.Bool
	cancel context.CancelFunc
}

func (s *cancelAfterLateReplyStore) Update(ctx context.Context, sc memy.Scope, fn func(memy.Bucket) error) error {
	err := s.Store.Update(ctx, sc, fn)
	if err == nil && s.arm.Swap(false) {
		s.cancel()
	}
	return err
}

func TestSweepDoesNotChargeLatePurgeReply(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			sweepDoesNotChargeLatePurgeReply(t, backend)
		})
	}
}

func sweepDoesNotChargeLatePurgeReply(t *testing.T, backend string) {
	t.Helper()
	// Arrange: pause the first callback for an already pending chunk.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	raw := &cancelAfterLateReplyStore{Store: raceStore(t, backend), cancel: cancel}
	f := newFixture(t, raw)
	gate := &auditPause{started: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	f.config.Sinks = []memy.Sink{gate}
	f = reloadEngine(t, f)
	seedCostCorpus(t, f, 1)
	req := memy.ForgetRequest{
		OperationID:   "erase",
		Selector:      memy.Selector{Kind: memy.SelectScope},
		Reason:        "erase",
		PolicyVersion: "v1",
		Limit:         1,
		MaxBytes:      1 << 20,
	}
	for {
		p, err := f.engine.Forget(ctx, f.actor, f.scope, "assist", req)
		if err != nil {
			t.Fatal(err)
		}
		if p.State == memy.PurgePending {
			break
		}
	}
	sweep := memy.SweepRequest{OperationID: "sweep", Limit: 10, MaxBytes: 1 << 20}
	var old memy.SweepResult
	var oldErr error
	done := make(chan struct{})
	go func() { defer close(done); old, oldErr = f.engine.Sweep(ctx, f.actor, f.scope, "assist", sweep) }()
	select {
	case <-gate.started:
	case <-done:
		t.Fatalf("unexpected early return: %v", oldErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Act: a second caller completes the purge before the first callback returns.
	fresh, err := f.engine.Sweep(ctx, f.actor, f.scope, "assist", sweep)
	if err != nil || len(fresh.Records) != 1 || fresh.Records[0].State != memy.PurgeComplete {
		t.Fatalf("retry %+v %v", fresh, err)
	}
	raw.arm.Store(true)
	resume()
	<-done

	// Assert: a late response preserves the receipt without charging another save.
	if !errors.Is(oldErr, context.Canceled) || len(old.Records) != 1 ||
		old.Records[0].State != memy.PurgeComplete {
		t.Fatalf("failed continuation %+v %v", old, oldErr)
	}
	if old.BudgetCharged != 0 {
		t.Errorf("no ack persisted by failed continuation, charged %d", old.BudgetCharged)
	}
}
