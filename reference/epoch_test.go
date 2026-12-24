package reference

import (
	"errors"
	"testing"

	"github.com/skosovsky/memy"
)

func TestIndexDelayedPurgeKeepsFreshCandidate(t *testing.T) {
	// Arrange: a duplicate has applied the first epoch before a fresh write.
	ctx := t.Context()
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "subject"}
	index := NewIndex[string]("index", nil)
	purge := memy.PurgeBatch{
		OperationID: "forget",
		Scope:       scope,
		Epoch:       1,
		Selector:    memy.Selector{Kind: memy.SelectScope, ID: ""},
		Records:     []string{"old"},
		Chunk:       1,
	}
	if _, err := index.Purge(ctx, purge); err != nil {
		t.Fatal(err)
	}
	candidate := memy.Candidate{RecordID: "fresh", Revision: 1}
	fence := memy.EpochFence{Scope: scope, Epoch: 2}
	if err := index.Stage(ctx, fence, candidate); err != nil {
		t.Fatal(err)
	}
	token := memy.VisibilityToken{Scope: scope, RecordID: candidate.RecordID, Revision: candidate.Revision}
	if err := index.Acknowledge(ctx, fence, token); err != nil {
		t.Fatal(err)
	}
	if err := index.Acknowledge(ctx, fence, token); err != nil {
		t.Fatalf("repeat publication: %v", err)
	}

	// Act: the delayed request arrives after publication.
	ack, err := index.Purge(ctx, purge)

	// Assert: the response is tied to the replay and the candidate remains visible.
	want := memy.PurgeAck{Sink: index.Name(), OperationID: purge.OperationID, Epoch: purge.Epoch, Chunk: purge.Chunk}
	if err != nil || ack != want {
		t.Fatalf("ack=%+v err=%v", ack, err)
	}
	result, err := index.Search(ctx, scope, "", memy.SearchOptions{MaxCandidates: 1})
	if err != nil || len(result.Candidates) != 1 || result.Candidates[0].RecordID != candidate.RecordID {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestProjectionPurgeKeepsEqualEpochAndForeignHandle(t *testing.T) {
	// Arrange: the same handle represents independently managed copies.
	ctx := t.Context()
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "subject"}
	foreign := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "another"}
	sink := NewProjectionSink("summary")
	ref := []memy.RevisionRef{{RecordID: "record", Revision: 1}}
	old := memy.EpochFence{Scope: scope, Epoch: 0}
	initial := memy.EpochFence{Scope: foreign, Epoch: 0}
	fresh := memy.EpochFence{Scope: scope, Epoch: 1}
	for _, fence := range []memy.EpochFence{old, initial} {
		if err := sink.Put(ctx, "same", fence, ref, []byte("copy")); err != nil {
			t.Fatal(err)
		}
	}
	batch := memy.PurgeBatch{
		OperationID: "remove", Scope: scope, Epoch: 1, Chunk: 1,
		Selector: memy.Selector{Kind: memy.SelectRecord, ID: "record"}, Records: []string{"record"},
	}
	first, err := sink.Purge(ctx, batch)
	if err != nil || sink.Contains(scope, "same") || !sink.Contains(foreign, "same") {
		t.Fatalf("first ack=%+v err=%v", first, err)
	}
	if putErr := sink.Put(ctx, "same", fresh, ref, []byte("fresh copy")); putErr != nil {
		t.Fatal(putErr)
	}

	// Act: replay the removal and attempt a delayed write from the old epoch.
	replay, err := sink.Purge(ctx, batch)
	stale := sink.Put(ctx, "stale", old, ref, []byte("old copy"))

	// Assert: equality is retained and the receiver cannot regress its epoch.
	if err != nil || replay != first || !errors.Is(stale, memy.ErrStaleInput) ||
		!sink.Contains(scope, "same") || !sink.Contains(foreign, "same") || sink.Contains(scope, "stale") {
		t.Fatalf("replay=%+v err=%v stale=%v", replay, err, stale)
	}
}

func TestEpochPurgeSelectorsAndReorderedChunks(t *testing.T) {
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "subject"}
	for _, selector := range []memy.Selector{
		{Kind: memy.SelectScope},
		{Kind: memy.SelectSubject, ID: scope.Subject},
		{Kind: memy.SelectRecord, ID: "selected"},
		{Kind: memy.SelectSource, ID: "source"},
	} {
		t.Run(string(selector.Kind), func(t *testing.T) { epochPurgeSelectorCase(t, scope, selector) })
	}
}

func epochPurgeSelectorCase(t *testing.T, scope memy.Scope, selector memy.Selector) {
	t.Helper()
	// Arrange: older entries in both index states and in the cache.
	ctx := t.Context()
	index := NewIndex[string]("index", nil)
	cache := NewProjectionSink("cache")
	old := memy.EpochFence{Scope: scope}
	selected := memy.VisibilityToken{Scope: scope, RecordID: "selected", Revision: 1}
	for _, id := range []string{"selected", "dependent", "other"} {
		ref := memy.RevisionRef{RecordID: id, Revision: 1}
		if err := index.Stage(ctx, old, memy.Candidate{RecordID: id, Revision: 1}); err != nil {
			t.Fatal(err)
		}
		if err := cache.Put(ctx, id, old, []memy.RevisionRef{ref}, []byte(id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Acknowledge(ctx, old, selected); err != nil {
		t.Fatal(err)
	}

	applyReorderedChunks(t, scope, selector, index, cache)

	// Assert: both chunks were applied. A late acknowledgement cannot publish.
	got, err := index.Search(ctx, scope, "", memy.SearchOptions{MaxCandidates: 5})
	if err != nil || len(got.Candidates) != 0 || cache.Contains(scope, "selected") ||
		cache.Contains(scope, "dependent") {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	dependent := memy.VisibilityToken{Scope: scope, RecordID: "dependent", Revision: 1}
	if ackErr := index.Acknowledge(ctx, old, dependent); !errors.Is(ackErr, memy.ErrStaleInput) {
		t.Fatalf("late ack=%v", ackErr)
	}
	wantOther := selector.Kind == memy.SelectRecord || selector.Kind == memy.SelectSource
	if cache.Contains(scope, "other") != wantOther {
		t.Fatalf("independent entry: want surviving=%v", wantOther)
	}
}

func applyReorderedChunks(t *testing.T, scope memy.Scope, selector memy.Selector, sinks ...memy.Sink) {
	t.Helper()
	ctx := t.Context()
	// Act: chunk 2 arrives before chunk 1, followed by a duplicate.
	for _, chunk := range []uint64{2, 1, 2} {
		records := []string{"selected"}
		if chunk == 2 {
			records = []string{"dependent"}
		}
		batch := memy.PurgeBatch{
			OperationID: "remove", Scope: scope, Epoch: 1, Chunk: chunk,
			Selector: selector, Records: records,
		}
		for _, sink := range sinks {
			ack, err := sink.Purge(ctx, batch)
			expected := memy.PurgeAck{Sink: sink.Name(), OperationID: "remove", Epoch: 1, Chunk: chunk}
			if err != nil || ack != expected {
				t.Fatalf("ack=%+v err=%v", ack, err)
			}
		}
	}
}

func TestIndexRestagesIndependentPendingUnderFreshFence(t *testing.T) {
	// Arrange: two revisions are pending when a limited revocation arrives.
	ctx := t.Context()
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "subject"}
	index := NewIndex[string]("index", nil)
	old := memy.EpochFence{Scope: scope, Epoch: 0}
	value := memy.Candidate{RecordID: "independent", Revision: 1}
	for _, candidate := range []memy.Candidate{{RecordID: "selected", Revision: 1}, value} {
		if err := index.Stage(ctx, old, candidate); err != nil {
			t.Fatal(err)
		}
	}
	batch := memy.PurgeBatch{
		OperationID: "remove", Scope: scope, Epoch: 1, Chunk: 1,
		Selector: memy.Selector{Kind: memy.SelectRecord, ID: "selected"}, Records: []string{"selected"},
	}
	if _, err := index.Purge(ctx, batch); err != nil {
		t.Fatal(err)
	}
	fence := memy.EpochFence{Scope: scope, Epoch: batch.Epoch}
	token := memy.VisibilityToken{Scope: scope, RecordID: value.RecordID, Revision: value.Revision}

	// Act: the outdated publication is rejected. The independent revision is restaged.
	stale := index.Acknowledge(ctx, old, token)
	unstaged := index.Acknowledge(ctx, fence, token)
	before, searchErr := index.Search(ctx, scope, "", memy.SearchOptions{MaxCandidates: 2})
	if !errors.Is(unstaged, memy.ErrNotFound) || searchErr != nil || len(before.Candidates) != 0 {
		t.Errorf("unstaged=%v before=%+v err=%v", unstaged, before, searchErr)
	}
	removed := index.Acknowledge(ctx, fence, memy.VisibilityToken{Scope: scope, RecordID: "selected", Revision: 1})
	if err := index.Stage(ctx, fence, value); err != nil {
		t.Fatal(err)
	}
	if err := index.Acknowledge(ctx, fence, token); err != nil {
		t.Fatal(err)
	}

	// Assert: only the independent revision becomes visible.
	result, err := index.Search(ctx, scope, "", memy.SearchOptions{MaxCandidates: 2})
	if !errors.Is(stale, memy.ErrStaleInput) || !errors.Is(removed, memy.ErrNotFound) ||
		err != nil || len(result.Candidates) != 1 || result.Candidates[0].RecordID != value.RecordID {
		t.Fatalf("stale=%v removed=%v result=%+v err=%v", stale, removed, result, err)
	}
}
