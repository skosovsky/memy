package reference

import (
	"bytes"
	"context"
	"sync"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/internal/purgebatch"
)

type artifact struct {
	epoch   memy.Version
	lineage []memy.RevisionRef
	data    []byte
}

// ProjectionSink stores offline summary/cache artifacts with lineage and
// deletion handles. Writes must execute inside Engine.WithDerivedWrite.
type ProjectionSink struct {
	mu        sync.Mutex
	name      string
	artifacts map[memy.Scope]map[string]artifact
	epochs    map[memy.Scope]memy.Version
	failure   error
}

// NewProjectionSink creates an empty managed projection participant.
func NewProjectionSink(name string) *ProjectionSink {
	return &ProjectionSink{
		name: name, artifacts: make(map[memy.Scope]map[string]artifact),
		epochs: make(map[memy.Scope]memy.Version), mu: sync.Mutex{}, failure: nil,
	}
}

// Name identifies the sink in durable purge receipts.
func (s *ProjectionSink) Name() string { return s.name }

// Put stores a detached artifact under a host-owned deletion handle.
func (s *ProjectionSink) Put(
	ctx context.Context,
	handle string,
	fence memy.EpochFence,
	lineage []memy.RevisionRef,
	data []byte,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if handle == "" || len(lineage) == 0 || len(data) == 0 {
		return memy.ErrInvalid
	}
	if err := validateWriteFence(fence); err != nil {
		return err
	}
	for _, ref := range lineage {
		if err := ref.Validate(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	scope := fence.Scope
	if fence.Epoch < s.epochs[scope] {
		return memy.ErrStaleInput
	}
	s.epochs[scope] = fence.Epoch
	if s.artifacts[scope] == nil {
		s.artifacts[scope] = make(map[string]artifact)
	}
	s.artifacts[scope][handle] = artifact{
		epoch:   fence.Epoch,
		lineage: append([]memy.RevisionRef(nil), lineage...),
		data:    bytes.Clone(data),
	}
	return nil
}

// Contains inspects metadata only; cached payload must be revalidated by core
// before serving. This adapter never exposes a raw payload read API.
func (s *ProjectionSink) Contains(scope memy.Scope, handle string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.artifacts[scope][handle]
	return ok
}

// FailPurge injects a deletion failure independently from canonical revoke.
func (s *ProjectionSink) FailPurge(err error) { s.mu.Lock(); defer s.mu.Unlock(); s.failure = err }

// Purge acknowledges after removing selected or dependent copies written
// before the batch epoch.
func (s *ProjectionSink) Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	if err := purgebatch.Validate(batch); err != nil {
		return memy.PurgeAck{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return memy.PurgeAck{}, err
	}
	if s.failure != nil {
		return memy.PurgeAck{}, s.failure
	}
	s.epochs[batch.Scope] = max(s.epochs[batch.Scope], batch.Epoch)
	selected := purgeSelection(batch)
	values := s.artifacts[batch.Scope]
	for handle, value := range values {
		if value.epoch >= batch.Epoch {
			continue
		}
		if selected == nil {
			delete(values, handle)
			continue
		}
		for _, ref := range value.lineage {
			if selected[ref.RecordID] {
				delete(values, handle)
				break
			}
		}
	}
	if len(values) == 0 {
		delete(s.artifacts, batch.Scope)
	}
	return memy.PurgeAck{Sink: s.name, OperationID: batch.OperationID, Epoch: batch.Epoch, Chunk: batch.Chunk}, nil
}

// ProjectorFunc binds an explicit version to a typed offline projection script.
type ProjectorFunc[P, R, O any] struct {
	PolicyVersion string
	Apply         func(context.Context, memy.Record[P, R]) (O, error)
}

// Version identifies the projection/cache representation.
func (p ProjectorFunc[P, R, O]) Version() string { return p.PolicyVersion }

// Project executes the script with already authorized canonical data.
func (p ProjectorFunc[P, R, O]) Project(ctx context.Context, record memy.Record[P, R]) (O, error) {
	if err := ctx.Err(); err != nil {
		var zero O
		return zero, err
	}
	if p.Apply == nil {
		var zero O
		return zero, memy.ErrInvalid
	}
	return p.Apply(ctx, record)
}
