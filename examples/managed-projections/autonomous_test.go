package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

// autonomousSearch owns both the delivery entry point and the provider's ID
// mapping. The provider itself would let Add upsert a previously deleted ID.
type autonomousSearch struct {
	mu       sync.Mutex
	index    *reference.Index[memy.RevisionRef]
	provider map[physicalID]memy.Candidate
}

type physicalID struct {
	scope memy.Scope
	ref   memy.RevisionRef
	epoch memy.Version
	known bool
}

func (s *autonomousSearch) Name() string { return s.index.Name() }

func (s *autonomousSearch) Search(
	ctx context.Context, scope memy.Scope, query memy.RevisionRef, options memy.SearchOptions,
) (memy.SearchResult, error) {
	return s.index.Search(ctx, scope, query, options)
}

func (s *autonomousSearch) Capabilities() memy.SearchCapabilities { return s.index.Capabilities() }

func (s *autonomousSearch) deliver(ctx context.Context, fence memy.EpochFence, ref memy.RevisionRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	candidate := memy.Candidate{RecordID: ref.RecordID, Revision: ref.Revision}
	if err := s.index.Stage(ctx, fence, candidate); err != nil {
		return err
	}
	s.add(physicalID{scope: fence.Scope, ref: ref, epoch: fence.Epoch, known: true}, candidate)
	return s.index.Acknowledge(ctx, fence, memy.VisibilityToken{
		Scope: fence.Scope, RecordID: ref.RecordID, Revision: ref.Revision,
	})
}

func (s *autonomousSearch) add(id physicalID, candidate memy.Candidate) { s.provider[id] = candidate }

func (s *autonomousSearch) Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ack, err := s.index.Purge(ctx, batch)
	if err != nil {
		return memy.PurgeAck{}, err
	}
	for id := range s.provider {
		if id.scope != batch.Scope {
			continue
		}
		// Unknown generations are quarantined at import. Remove them before
		// rebuilding the provider from the approved canonical revisions.
		if !id.known || id.epoch >= batch.Epoch {
			continue
		}
		if batch.Selector.Kind == memy.SelectScope || batch.Selector.Kind == memy.SelectSubject {
			delete(s.provider, id)
			continue
		}
		if slices.Contains(batch.Records, id.ref.RecordID) {
			delete(s.provider, id)
		}
	}
	return ack, nil
}

var (
	_ memy.Search[memy.RevisionRef] = (*autonomousSearch)(nil)
	_ memy.Sink                     = (*autonomousSearch)(nil)
)

func Example_autonomousDelivery() {
	ctx := context.Background()
	scope := memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"}
	old := memy.EpochFence{Scope: scope}
	fresh := memy.EpochFence{Scope: scope, Epoch: 2}
	oldRef := memy.RevisionRef{RecordID: "old-note", Revision: 1}
	newRef := memy.RevisionRef{RecordID: "new-note", Revision: 1}
	rebuildRef := memy.RevisionRef{RecordID: "approved-note", Revision: 1}
	adapter := &autonomousSearch{
		index: reference.NewIndex("autonomous", func(ref memy.RevisionRef, candidate memy.Candidate) bool {
			return ref == (memy.RevisionRef{RecordID: candidate.RecordID, Revision: candidate.Revision})
		}),
		provider: make(map[physicalID]memy.Candidate),
	}
	adapter.add(physicalID{scope: scope, ref: rebuildRef}, memy.Candidate{RecordID: rebuildRef.RecordID, Revision: 1})
	options := memy.SearchOptions{MaxCandidates: 1}
	legacy, _ := adapter.Search(ctx, scope, rebuildRef, options)
	fmt.Println("legacy visible:", len(legacy.Candidates))

	// At the host, both deliveries are prepared through WithDerivedWrite.
	// Hold one already prepared envelope in the queue until after revoke.
	lateAdd := func() error { return adapter.deliver(ctx, old, oldRef) }
	fmt.Println("first delivery:", lateAdd())
	batch := memy.PurgeBatch{
		OperationID: "remove", Scope: scope, Epoch: 1, Chunk: 1,
		Selector: memy.Selector{Kind: memy.SelectRecord, ID: oldRef.RecordID}, Records: []string{oldRef.RecordID},
	}
	ack, err := adapter.Purge(ctx, batch)
	fmt.Println("purge:", ack.Sink, ack.OperationID, ack.Epoch, ack.Chunk, err)
	fmt.Println("late Add rejected:", errors.Is(lateAdd(), memy.ErrStaleInput))
	_, revived := adapter.provider[physicalID{scope: scope, ref: oldRef, epoch: old.Epoch, known: true}]
	fmt.Println("old physical ID revived:", revived)

	// Rebuild only the independently approved revision under a current fence.
	delete(adapter.provider, physicalID{scope: scope, ref: rebuildRef})
	fmt.Println("new delivery:", adapter.deliver(ctx, fresh, newRef))
	fmt.Println("rebuild:", adapter.deliver(ctx, fresh, rebuildRef))
	older, _ := adapter.Search(ctx, scope, oldRef, options)
	current, _ := adapter.Search(ctx, scope, newRef, options)
	rebuilt, _ := adapter.Search(ctx, scope, rebuildRef, options)
	fmt.Println("old, new, rebuilt:", len(older.Candidates), len(current.Candidates), len(rebuilt.Candidates))

	// Output:
	// legacy visible: 0
	// first delivery: <nil>
	// purge: autonomous remove 1 1 <nil>
	// late Add rejected: true
	// old physical ID revived: false
	// new delivery: <nil>
	// rebuild: <nil>
	// old, new, rebuilt: 0 1 1
}
