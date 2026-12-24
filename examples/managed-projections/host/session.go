// Package host is a typed offline consumer of canonical memory and checkpoint ports.
package host

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/sqlite"
)

const Purpose = "assist"
const purgeBytes = 64 << 20
const purgeLimit = 256

// MaxBodyBytes is this host's trusted limit for one stored body.
const MaxBodyBytes = 1 << 20

// Result is the complete projected recall that this host stores.
type Result = memy.ProjectedRecallResult[string, string]

// Query is a consumer-owned structured query, not a core text requirement.
type Query struct{ Refs []memy.RevisionRef }

// Session owns two independent persistent databases and explicit host ports.
type Session struct {
	Engine      *memy.Engine[string, string, string]
	Canonical   *sqlite.Store
	Checkpoints *checkpoint.Store
	Policy      *reference.Policy[string]
	Sources     *reference.Registry[string]
	Clock       *reference.Clock
}

// Open recovers the databases; host grants and source registry are provisioned separately.
func Open(ctx context.Context, dir string) (*Session, error) {
	canonical, err := sqlite.Open(ctx, filepath.Join(dir, "canonical.db"), sqlite.Options{Fault: nil})
	if err != nil {
		return nil, err
	}
	checkpoints, err := checkpoint.Open(ctx, filepath.Join(dir, "checkpoints.db"), "checkpoint")
	if err != nil {
		_ = canonical.Close()
		return nil, err
	}
	policy := reference.NewPolicy(func(identity string) string { return identity })
	sources := reference.NewRegistry[string](memy.JSONCodec[string]{})
	clock := reference.NewClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
	e, err := memy.New(
		memy.Config[string, string, string]{
			Store:          canonical,
			Authority:      policy,
			Sources:        sources,
			Clock:          clock,
			Retention:      reference.Retain[string]{Version: "retain", ExpiresAt: time.Time{}},
			PayloadCodec:   memy.JSONCodec[string]{},
			ReferenceCodec: memy.JSONCodec[string]{},
			Sinks:          []memy.Sink{checkpoints},
			Reintroduction: nil,
		},
	)
	if err != nil {
		_ = canonical.Close()
		_ = checkpoints.Close()
		return nil, err
	}
	return &Session{
		Engine:      e,
		Canonical:   canonical,
		Checkpoints: checkpoints,
		Policy:      policy,
		Sources:     sources,
		Clock:       clock,
	}, nil
}

// Close closes both databases without deleting their durable files.
func (s *Session) Close() error { return errors.Join(s.Canonical.Close(), s.Checkpoints.Close()) }

// Provision grants distinct writer, reviewer and reader responsibilities.
func (s *Session) Provision(scope memy.Scope) error {
	s.Policy.Grant("writer", scope, "host-policy", memy.ActionPropose)
	s.Policy.Grant("reviewer", scope, "host-policy", memy.ActionAccept, memy.ActionCommit)
	s.Policy.Grant("reader", scope, "host-policy", memy.ActionRead, memy.ActionForget)
	return s.Sources.Put(scope, memy.Source[string]{ID: "source", Revision: "current", Reference: "host://source"})
}

// Seed explicitly remembers, separately reviews and conditionally commits one input.
func (s *Session) Seed(ctx context.Context, scope memy.Scope, id, value string) (memy.RevisionRef, error) {
	proposal, err := s.Engine.Remember(
		ctx,
		"writer",
		scope,
		"remember-"+id,
		Purpose,
		memy.Suggestion[string, string]{
			Payload:       value,
			Sources:       []memy.Source[string]{{ID: "source", Revision: "current", Reference: "host://source"}},
			Evidence:      "explicit host input",
			Extractor:     "host",
			ObservedAt:    s.Clock.Now(),
			Valid:         memy.Interval{Known: false, From: time.Time{}, To: time.Time{}},
			ExpiresAt:     time.Time{},
			Lineage:       nil,
			Losses:        nil,
			Uncertainties: nil,
		},
	)
	if err != nil {
		return memy.RevisionRef{}, err
	}
	accepted, err := s.Engine.Accept(ctx, "reviewer", scope, proposal.ID, proposal.Digest, proposal.Revision, Purpose)
	if err != nil {
		return memy.RevisionRef{}, err
	}
	receipt, err := s.Engine.Commit(
		ctx,
		"reviewer",
		scope,
		Purpose,
		memy.CommitRequest{
			OperationID: "commit-" + id,
			ProposalID:  proposal.ID,
			Acceptance:  accepted,
			RecordID:    id,
			Expected:    0,
			Reconcile: memy.Reconciliation{
				Mode:          memy.Append,
				Related:       nil,
				PolicyVersion: "resolver",
				Basis:         "reviewed explicit input",
			},
		},
	)
	return memy.RevisionRef{RecordID: receipt.RecordID, Revision: receipt.Revision}, err
}

// Search returns IDs/revisions and honest rank-only native evidence.
type Search struct{}

func (Search) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, Visibility: false, BoundedCandidates: true}
}

func (Search) Search(
	ctx context.Context,
	_ memy.Scope,
	q Query,
	options memy.SearchOptions,
) (memy.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return memy.SearchResult{}, err
	}
	if options.Minimum != nil {
		return memy.SearchResult{}, memy.ErrUnsupported
	}
	if options.MaxCandidates < 1 || options.MaxCandidates > memy.MaxSearchCandidates {
		return memy.SearchResult{}, memy.ErrInvalid
	}
	result := memy.SearchResult{
		Candidates:          nil,
		Coverage:            []memy.Coverage{{Backend: "host-search", Status: "ready", MinimumSatisfied: false}},
		CandidatesTruncated: len(q.Refs) > options.MaxCandidates,
	}
	for i, ref := range q.Refs[:min(len(q.Refs), options.MaxCandidates)] {
		result.Candidates = append(
			result.Candidates,
			memy.Candidate{
				RecordID: ref.RecordID,
				Revision: ref.Revision,
				Score:    memy.Score{Present: false, Value: 0},
				Signals: []memy.SearchSignal{
					{Backend: "host-search", Rank: i + 1, Score: memy.Score{Present: false, Value: 0}},
				},
			},
		)
	}
	return result, nil
}

// Prepare captures a pre-projection fence and a detached canonical result.
// A positive limit packs the whole JSON body and lists the omitted revisions.
func (s *Session) Prepare(
	ctx context.Context,
	scope memy.Scope,
	refs []memy.RevisionRef,
	limit uint64,
) (memy.EpochFence, Result, error) {
	fence, err := s.Engine.Fence(ctx, "reader", scope, Purpose)
	if err != nil {
		return fence, Result{}, err
	}
	var budget *memy.ProjectionBudget[string, string]
	if limit > 0 {
		budget = &memy.ProjectionBudget[string, string]{
			Max:    limit,
			Codec:  memy.JSONCodec[string]{},
			Policy: reference.JSONPacking[string, string]{RejectOversized: false},
		}
	}
	result, err := memy.RecallProjected(
		ctx,
		s.Engine,
		"reader",
		scope,
		Query{Refs: refs},
		Search{},
		memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read: memy.ReadOptions{
				Purpose:          Purpose,
				ValidAsOf:        time.Time{},
				RecordedAsOf:     time.Time{},
				IncludeUnknown:   false,
				IncludeConflicts: false,
			},
			Search: memy.SearchOptions{MaxCandidates: memy.MaxSearchCandidates, Minimum: nil},
			Limit:  memy.MaxSearchCandidates,
		},
		reference.ProjectorFunc[string, string, string]{
			PolicyVersion: "host-projection",
			Apply:         func(ctx context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, ctx.Err() },
		},
		budget,
	)
	return fence, result, err
}

// Persist stores the exact JSON body and every selected or omitted revision within a synchronous gate.
func (s *Session) Persist(ctx context.Context, fence memy.EpochFence, handle string, result Result) (string, error) {
	body, err := envelope.PrepareJSON(fence.Scope, result, MaxBodyBytes)
	if err != nil {
		return "", err
	}
	var key string
	err = s.Engine.WithDerivedWrite(ctx, "reader", fence, Purpose, body.Lineage, func(ctx context.Context) error {
		var writeErr error
		key, writeErr = s.Checkpoints.Put(
			ctx,
			fence,
			checkpoint.Artifact{Scope: fence.Scope, Handle: handle, Lineage: body.Lineage, Data: body.Data},
		)
		return writeErr
	})
	return key, err
}

// Decode is the only representation this host accepts for its own checkpoints.
func Decode(scope memy.Scope, lineage []memy.RevisionRef, data []byte) (Result, error) {
	return envelope.ValidateJSON[string, string](scope, lineage, data, MaxBodyBytes)
}

// Read delivers a checkpoint after its body, lineage and canonical state agree.
func (s *Session) Read(ctx context.Context, scope memy.Scope, key string) (checkpoint.Delivery[Result], error) {
	return checkpoint.ReadValidated(ctx, s.Checkpoints, s.Engine, "reader", scope, Purpose, key, Decode)
}

// Forget resumes the same durable operation until each bounded canonical page is covered.
// A pending sink failure is returned to the host scheduler, never called complete.
func (s *Session) Forget(ctx context.Context, scope memy.Scope, ref memy.RevisionRef) (memy.PurgeReceipt, error) {
	request := memy.ForgetRequest{
		OperationID:   "forget-" + ref.RecordID,
		Selector:      memy.Selector{Kind: memy.SelectRecord, ID: ref.RecordID},
		Expected:      []memy.RevisionRef{ref},
		Reason:        "host revoked",
		PolicyVersion: "delete",
		Limit:         purgeLimit,
		MaxBytes:      purgeBytes,
	}
	for {
		receipt, err := s.Engine.Forget(ctx, "reader", scope, Purpose, request)
		if err != nil {
			return receipt, err
		}
		unattempted := false
		for _, sink := range receipt.Sinks {
			if !sink.Acknowledged && sink.ErrorCode == "" {
				unattempted = true
			}
		}
		if receipt.State != memy.RevocationCommitted && (receipt.State != memy.PurgePending || !unattempted) {
			return receipt, nil
		}
	}
}
