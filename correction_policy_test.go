package memy_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/sqlite"
)

const correctedValue = "new value"

// corrections runs a scenario on both stores.
func corrections(t *testing.T, run func(*testing.T, memy.Store)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { run(t, nil) })
	t.Run("sqlite", func(t *testing.T) {
		store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "memory.db"), sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		run(t, store)
	})
}

// secondSource registers a source that carries nothing from the first one.
func secondSource(t *testing.T, f *fixture) {
	t.Helper()
	f.source = memy.Source[sourceRef]{
		ID: "source-2", Revision: "r1", Reference: sourceRef{URI: "host://source-2"},
	}
	if err := f.sources.Put(f.scope, f.source); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) read(t *testing.T, id string) (memy.Record[preference, sourceRef], error) {
	t.Helper()
	return f.engine.Get(t.Context(), f.actor, f.scope, id, memy.ReadOptions{Purpose: "assist"})
}

func (f fixture) recall(
	ctx context.Context, index *reference.Index[string], id string, minimum *memy.VisibilityToken,
) (memy.RecallResult[preference, sourceRef], error) {
	return memy.Recall(ctx, f.engine, f.actor, f.scope, id, index, memy.ScoreRanker[preference, sourceRef]{},
		memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: "assist"},
			Search: memy.SearchOptions{MaxCandidates: 10, Minimum: minimum},
			Limit:  1,
		})
}

// publish stages one revision and its cached copy under the lineage of that revision.
func (f fixture) publish(
	t *testing.T, index *reference.Index[string], cache *reference.ProjectionSink,
	receipt memy.CommitReceipt, handle string,
) memy.EpochFence {
	t.Helper()
	fence, err := f.engine.Fence(t.Context(), f.actor, f.scope, "assist")
	if err != nil {
		t.Fatal(err)
	}
	refs := []memy.RevisionRef{{RecordID: receipt.RecordID, Revision: receipt.Revision}}
	err = f.engine.WithDerivedWrite(t.Context(), f.actor, fence, "assist", refs, func(ctx context.Context) error {
		candidate := memy.Candidate{RecordID: receipt.RecordID, Revision: receipt.Revision, Score: memy.ScoreOf(1)}
		if stageErr := index.Stage(ctx, fence, candidate); stageErr != nil {
			return stageErr
		}
		return cache.Put(ctx, handle, fence, refs, []byte(correctedValue))
	})
	if err != nil {
		t.Fatal(err)
	}
	return fence
}

func (f fixture) withdraw(t *testing.T, operation, source string) {
	t.Helper()
	receipt, err := fullForget(t.Context(), f.engine, f.actor, f.scope, "assist", memy.ForgetRequest{
		OperationID:   operation,
		Selector:      memy.Selector{Kind: memy.SelectSource, ID: source},
		Reason:        "withdraw",
		PolicyVersion: "policy/v1",
	})
	if err != nil || receipt.State != memy.PurgeComplete {
		t.Fatalf("withdraw: %v %v", receipt.State, err)
	}
}

func (f fixture) projected(t *testing.T, id string) (string, error) {
	t.Helper()
	result, err := memy.Project(t.Context(), f.engine, f.actor, f.scope, id, memy.ReadOptions{Purpose: "assist"},
		reference.ProjectorFunc[preference, sourceRef, string]{
			PolicyVersion: "projection/v1",
			Apply: func(_ context.Context, r memy.Record[preference, sourceRef]) (string, error) {
				return r.Payload.Value, nil
			},
		})
	return result.Output, err
}

// TestAuditIndependentCorrection corrects a fact of source A with an independent
// source B. The record ID chosen by the host decides whether B outlives A.
func TestAuditIndependentCorrection(t *testing.T) {
	for _, id := range []string{"timezone", "replacement"} {
		t.Run(id, func(t *testing.T) {
			corrections(t, func(t *testing.T, store memy.Store) { independentCorrection(t, store, id) })
		})
	}
}

func independentCorrection(t *testing.T, store memy.Store, id string) {
	t.Helper()
	// Arrange: only A is visible in the index.
	f, index, cache := withSinksStore(t, store)
	first, fence := staged(t, f, index, cache)
	if err := index.Acknowledge(t.Context(), fence, first.Visibility); err != nil {
		t.Fatal(err)
	}
	old := f.source
	secondSource(t, &f)
	var expected memy.Version
	if id == first.RecordID {
		expected = first.Revision
	}
	proposal := f.propose(t, "correct", correctedValue, memy.Interval{})
	receipt := f.commit(t, f.acceptedRequest(t, "commit-correction", id, expected, proposal, memy.Supersede,
		memy.RevisionRef{RecordID: first.RecordID, Revision: first.Revision}))
	// Act and assert: canonical reads are current, the lagging index gives nothing.
	current, err := f.read(t, id)
	if err != nil || current.Payload.Value != correctedValue || len(current.Provenance.Lineage) != 0 {
		t.Fatalf("correction: %+v %v", current, err)
	}
	stale, err := f.recall(t.Context(), index, first.RecordID, nil)
	if err != nil || len(stale.Records) != 0 || stale.Progress.CanonicalFiltered != 1 {
		t.Fatalf("stale index: %+v %v", stale.Progress, err)
	}
	requireFresh(t, f, index, cache, receipt)
	f.withdraw(t, "forget-old", old.ID)
	if id == first.RecordID {
		requireForgotten(t, f, index, cache, receipt)
	} else {
		requireKept(t, f, index, cache, receipt)
	}
	requireNoRevival(t, f, index, old, first, id)
}

// requireFresh waits for the exact revision: pending before the acknowledgement.
func requireFresh(
	t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	receipt memy.CommitReceipt,
) {
	t.Helper()
	fence := f.publish(t, index, cache, receipt, "copy-b")
	limited, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	pending, err := f.recall(limited, index, receipt.RecordID, &receipt.Visibility)
	if !errors.Is(err, memy.ErrVisibilityPending) || len(pending.Records) != 0 {
		t.Fatalf("pending: %+v %v", pending, err)
	}
	if err = index.Acknowledge(t.Context(), fence, receipt.Visibility); err != nil {
		t.Fatal(err)
	}
	wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	fresh, err := f.recall(wait, index, receipt.RecordID, &receipt.Visibility)
	if err != nil || len(fresh.Records) != 1 || fresh.Records[0].Record.Payload.Value != correctedValue ||
		fresh.Records[0].Record.Revision != receipt.Revision {
		t.Fatalf("fresh: %+v %v", fresh, err)
	}
}

func requireForgotten(
	t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	receipt memy.CommitReceipt,
) {
	t.Helper()
	_, readErr := f.read(t, receipt.RecordID)
	output, projectErr := f.projected(t, receipt.RecordID)
	found, recallErr := f.recall(t.Context(), index, receipt.RecordID, nil)
	if !errors.Is(readErr, memy.ErrNotFound) || !errors.Is(projectErr, memy.ErrNotFound) || output != "" ||
		recallErr != nil || len(found.Records) != 0 {
		t.Fatalf("read=%v project=%v recall=%+v %v", readErr, projectErr, found, recallErr)
	}
	if cache.Contains(f.scope, "summary-1") || cache.Contains(f.scope, "copy-b") {
		t.Fatal("a cached copy survived its history")
	}
}

func requireKept(
	t *testing.T, f fixture, index *reference.Index[string], cache *reference.ProjectionSink,
	receipt memy.CommitReceipt,
) {
	t.Helper()
	record, readErr := f.read(t, receipt.RecordID)
	output, projectErr := f.projected(t, receipt.RecordID)
	found, recallErr := f.recall(t.Context(), index, receipt.RecordID, nil)
	if readErr != nil || projectErr != nil || recallErr != nil || record.Payload.Value != correctedValue ||
		output != correctedValue || len(found.Records) != 1 {
		t.Fatalf("read=%v project=%q %v recall=%+v %v", readErr, output, projectErr, found, recallErr)
	}
	if cache.Contains(f.scope, "summary-1") || !cache.Contains(f.scope, "copy-b") {
		t.Fatal("the cache does not follow the lineage of its copies")
	}
}

// requireNoRevival repeats every step that could bring the old fact back.
func requireNoRevival(
	t *testing.T, f fixture, index *reference.Index[string], old memy.Source[sourceRef],
	first memy.CommitReceipt, id string,
) {
	t.Helper()
	before, beforeErr := f.read(t, id)
	// Act: the source returns, the index confirms again, maintenance runs.
	if err := f.sources.Put(f.scope, old); err != nil {
		t.Fatal(err)
	}
	fence, err := f.engine.Fence(t.Context(), f.actor, f.scope, "assist")
	if err != nil {
		t.Fatal(err)
	}
	ackErr := index.Acknowledge(t.Context(), fence, first.Visibility)
	if _, err = fullSweep(t.Context(), f.engine, f.actor, f.scope, "assist", "sweep"); err != nil {
		t.Fatal(err)
	}
	proposal := f.propose(t, "again", "again", memy.Interval{})
	request := f.acceptedRequest(t, "commit-again", first.RecordID, 0, proposal, memy.Append)
	_, reuseErr := f.engine.Commit(t.Context(), f.actor, f.scope, "assist", request)
	_, oldErr := f.read(t, first.RecordID)
	found, recallErr := f.recall(t.Context(), index, first.RecordID, nil)
	after, afterErr := f.read(t, id)
	// Assert.
	if !errors.Is(ackErr, memy.ErrNotFound) || !errors.Is(reuseErr, memy.ErrRevoked) ||
		!errors.Is(oldErr, memy.ErrNotFound) ||
		recallErr != nil ||
		len(found.Records) != 0 {
		t.Fatalf("ack=%v reuse=%v old=%v recall=%+v %v", ackErr, reuseErr, oldErr, found, recallErr)
	}
	if !errors.Is(afterErr, beforeErr) || after.Revision != before.Revision || after.Payload != before.Payload {
		t.Fatalf("correction changed: %+v %v, was %+v %v", after, afterErr, before, beforeErr)
	}
}

// TestDerivedCorrectionFollowsItsInput declares B as derived from an active A.
func TestDerivedCorrectionFollowsItsInput(t *testing.T) {
	corrections(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		f, index, cache := withSinksStore(t, store)
		first, _ := staged(t, f, index, cache)
		old := f.source.ID
		secondSource(t, &f)
		request := f.derivedRequest(t, first, memy.Append)
		receipt := f.commit(t, request)
		f.publish(t, index, cache, receipt, "copy-b")
		before, beforeErr := f.read(t, "derived")
		input, inputErr := f.read(t, first.RecordID)
		cached := cache.Contains(f.scope, "copy-b")
		// Act.
		f.withdraw(t, "forget-old", old)
		_, afterErr := f.read(t, "derived")
		_, projectErr := f.projected(t, "derived")
		// Assert.
		if beforeErr != nil || inputErr != nil || before.Payload.Value != correctedValue ||
			input.State != memy.Active || !cached {
			t.Fatalf("before: %+v %v input %v cached=%t", before, beforeErr, inputErr, cached)
		}
		if !errors.Is(afterErr, memy.ErrNotFound) || !errors.Is(projectErr, memy.ErrNotFound) ||
			cache.Contains(f.scope, "copy-b") {
			t.Fatalf("after: read=%v project=%v", afterErr, projectErr)
		}
	})
}

// TestDerivedCorrectionCannotReplaceItsInput joins Lineage and Supersede on one
// revision. The commit would take away its own active input.
func TestDerivedCorrectionCannotReplaceItsInput(t *testing.T) {
	corrections(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		f, index, cache := withSinksStore(t, store)
		first, _ := staged(t, f, index, cache)
		secondSource(t, &f)
		refs := []memy.RevisionRef{{RecordID: first.RecordID, Revision: first.Revision}}
		request := f.derivedRequest(t, first, memy.Supersede, refs...)
		same := request
		same.OperationID, same.RecordID, same.Expected = "commit-same", first.RecordID, first.Revision
		before, err := f.read(t, first.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		// Act: the retry proves that the refused transaction left no receipt.
		refused, commitErr := f.engine.Commit(t.Context(), f.actor, f.scope, "assist", request)
		_, retryErr := f.engine.Commit(t.Context(), f.actor, f.scope, "assist", request)
		_, sameErr := f.engine.Commit(t.Context(), f.actor, f.scope, "assist", same)
		after, afterErr := f.read(t, first.RecordID)
		_, derivedErr := f.read(t, "derived")
		// Assert.
		if !errors.Is(commitErr, memy.ErrStaleInput) || !errors.Is(retryErr, memy.ErrStaleInput) ||
			!errors.Is(
				sameErr,
				memy.ErrInvalid,
			) || errors.Is(sameErr, memy.ErrStaleInput) || refused.CanonicalCommitted {
			t.Fatalf("commit=%v retry=%v same ID=%v %+v", commitErr, retryErr, sameErr, refused)
		}
		if afterErr != nil || after.State != memy.Active || after.Revision != before.Revision ||
			after.Payload != before.Payload || !after.RecordedAt.Equal(before.RecordedAt) ||
			!slices.Equal(after.Provenance.Sources, before.Provenance.Sources) ||
			!errors.Is(derivedErr, memy.ErrNotFound) || !cache.Contains(f.scope, "summary-1") {
			t.Fatalf("input: %+v %v derived: %v", after, afterErr, derivedErr)
		}
	})
}

func (f fixture) derivedRequest(
	t *testing.T, input memy.CommitReceipt, mode memy.ReconcileMode, related ...memy.RevisionRef,
) memy.CommitRequest {
	t.Helper()
	suggestion := f.suggestion(correctedValue, memy.Interval{})
	suggestion.Lineage = []memy.RevisionRef{{RecordID: input.RecordID, Revision: input.Revision}}
	proposal, err := f.engine.Remember(t.Context(), f.actor, f.scope, "derive", "assist", suggestion)
	if err != nil {
		t.Fatal(err)
	}
	return f.acceptedRequest(t, "commit-derived", "derived", 0, proposal, mode, related...)
}
