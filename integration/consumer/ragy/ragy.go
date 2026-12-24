// Package ragy lets a memy host search with ragy documents. It carries only the
// canonical identity, the rank and the measured score of a document. The indexed
// text never leaves the package: memy reads the payload from canonical storage.
//
// Import it under another name when the program also uses
// github.com/skosovsky/ragy.
package ragy

import (
	"context"
	"fmt"

	"github.com/skosovsky/ragy/retrieval"

	"github.com/skosovsky/memy"
)

// Coverage states that a backend can report in [Batch].
const (
	StatusReady       = "ready"
	StatusEventual    = "eventual"
	StatusPending     = "pending"
	StatusDegraded    = "degraded"
	StatusUnavailable = "unavailable"
)

// Reference is the canonical identity that a host keeps in its index metadata.
type Reference struct {
	Scope memy.Scope
	Ref   memy.RevisionRef
}

// Batch is one answer of the host backend, best document first. Truncated tells
// that the backend itself left matching documents out.
type Batch[M any] struct {
	Documents []retrieval.Document[M]
	Status    string
	Truncated bool
}

// Config leaves transport, identity, the score scale and ranking with the host.
type Config[Q, M any] struct {
	// Backend names this source in coverage and in every signal.
	Backend string
	// Scale is the only accepted scale of a measured score. Leave it empty to
	// accept documents without a score only.
	Scale retrieval.ScoreSemantics
	// Retrieve asks the backend for at most limit documents of one exact scope.
	// It checks the ragy access binding and returns an error if the permission
	// has expired or cannot be confirmed.
	Retrieve func(ctx context.Context, scope memy.Scope, query Q, limit int) (Batch[M], error)
	// Reference reads the canonical identity from a document.
	Reference func(retrieval.Document[M]) (Reference, error)
	// Rank derives the ranking score from the native evidence, which it cannot
	// change. ReciprocalRank and MeasuredScore are ready rules.
	Rank func(memy.SearchSignal) (memy.Score, error)
}

// ReciprocalRank scores a candidate as 1/rank and ignores the measured score.
func ReciprocalRank(signal memy.SearchSignal) (memy.Score, error) {
	if signal.Rank < 1 {
		return memy.Score{}, memy.ErrInvalid
	}
	return memy.ScoreOf(1 / float64(signal.Rank)), nil
}

// MeasuredScore ranks by the measured score. An unmeasured candidate stays without
// a score, and memy.ScoreRanker puts it last.
func MeasuredScore(signal memy.SearchSignal) (memy.Score, error) { return signal.Score, nil }

// Search is a [memy.Search] over a host backend. Copies are safe for concurrent use
// if the callbacks are.
type Search[Q, M any] struct{ config Config[Q, M] }

// New checks that the host supplied every callback and a backend name.
func New[Q, M any](config Config[Q, M]) (Search[Q, M], error) {
	if config.Backend == "" || config.Retrieve == nil || config.Reference == nil || config.Rank == nil {
		return Search[Q, M]{}, memy.ErrInvalid
	}
	return Search[Q, M]{config: config}, nil
}

// Capabilities declares scoped and bounded search. The adapter cannot prove that
// an exact revision is visible, so it does not declare Visibility.
func (Search[Q, M]) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, Visibility: false, BoundedCandidates: true}
}

// Search returns candidates in backend order. Documents beyond MaxCandidates are
// dropped before ranking and reported through CandidatesTruncated. One foreign,
// damaged or repeated document refuses the whole answer.
func (s Search[Q, M]) Search(
	ctx context.Context,
	scope memy.Scope,
	query Q,
	options memy.SearchOptions,
) (memy.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return memy.SearchResult{}, err
	}
	if s.config.Retrieve == nil || scope.Validate() != nil || options.MaxCandidates < 1 ||
		options.MaxCandidates > memy.MaxSearchCandidates {
		return memy.SearchResult{}, memy.ErrInvalid
	}
	if options.Minimum != nil {
		return memy.SearchResult{}, memy.ErrUnsupported
	}
	batch, err := s.config.Retrieve(ctx, scope, query, options.MaxCandidates)
	if err = settled(ctx, err); err != nil {
		return memy.SearchResult{}, err
	}
	if !validStatus(batch) {
		return memy.SearchResult{}, memy.ErrInvalid
	}
	candidates, err := s.candidates(ctx, scope, batch.Documents)
	if err != nil {
		return memy.SearchResult{}, err
	}
	truncated := batch.Truncated
	if len(candidates) > options.MaxCandidates {
		candidates, truncated = candidates[:options.MaxCandidates:options.MaxCandidates], true
	}
	if err = s.rank(ctx, candidates); err != nil {
		return memy.SearchResult{}, err
	}
	return memy.SearchResult{
		Candidates: candidates,
		Coverage: []memy.Coverage{
			{Backend: s.config.Backend, Status: batch.Status, MinimumSatisfied: false},
		},
		CandidatesTruncated: truncated,
	}, nil
}

// settled looks at a host call before its value: an error of the host stays, and a
// value that arrives after a cancellation is not judged at all.
func settled(ctx context.Context, err error) error {
	if err != nil {
		return err
	}
	return ctx.Err()
}

// candidates checks every document, including those that will be dropped: one
// foreign document means that the backend ignored the scope.
func (s Search[Q, M]) candidates(
	ctx context.Context,
	scope memy.Scope,
	documents []retrieval.Document[M],
) ([]memy.Candidate, error) {
	candidates := make([]memy.Candidate, 0, len(documents))
	seen := make(map[memy.RevisionRef]bool, len(documents))
	for i, document := range documents {
		candidate, err := s.candidate(ctx, scope, i+1, document)
		if err != nil {
			return nil, err
		}
		ref := memy.RevisionRef{RecordID: candidate.RecordID, Revision: candidate.Revision}
		if seen[ref] {
			return nil, fmt.Errorf("%w: document %d repeats a revision", memy.ErrInvalid, i+1)
		}
		seen[ref] = true
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// candidate reads identity and native evidence. It names a refused document by its
// position: ragy errors may quote it.
func (s Search[Q, M]) candidate(
	ctx context.Context,
	scope memy.Scope,
	position int,
	document retrieval.Document[M],
) (memy.Candidate, error) {
	if retrieval.ValidateDocument(document) != nil {
		return memy.Candidate{}, fmt.Errorf("%w: document %d", memy.ErrInvalid, position)
	}
	reference, err := s.config.Reference(document)
	if err = settled(ctx, err); err != nil {
		return memy.Candidate{}, err
	}
	if reference.Scope != scope {
		return memy.Candidate{}, memy.ErrScopeViolation
	}
	if reference.Ref.Validate() != nil {
		return memy.Candidate{}, fmt.Errorf("%w: document %d has no exact revision", memy.ErrInvalid, position)
	}
	signal := memy.SearchSignal{
		Backend: s.config.Backend,
		Rank:    document.Rank,
		Score:   memy.Score{Present: false, Value: 0},
	}
	if signal.Rank == 0 {
		signal.Rank = position
	}
	if document.ScoreState.IsScored() {
		// A normalized score is derived from ranks, so it is not native evidence.
		if document.ScoreState != retrieval.ScorePresent || document.ScoreSemantics != s.config.Scale {
			return memy.Candidate{}, fmt.Errorf("%w: score scale of document %d", memy.ErrUnsupported, position)
		}
		signal.Score = memy.ScoreOf(document.Score)
	}
	return memy.Candidate{
		RecordID: reference.Ref.RecordID, Revision: reference.Ref.Revision,
		Score: memy.Score{Present: false, Value: 0}, Signals: []memy.SearchSignal{signal},
	}, nil
}

// rank applies the host rule to the candidates that remain after truncation.
func (s Search[Q, M]) rank(ctx context.Context, candidates []memy.Candidate) error {
	for i := range candidates {
		score, err := s.config.Rank(candidates[i].Signals[0])
		if err = settled(ctx, err); err != nil {
			return err
		}
		if score.Validate() != nil {
			return fmt.Errorf("%w: ranking score of candidate %d", memy.ErrInvalid, i+1)
		}
		candidates[i].Score = score
	}
	return nil
}

func validStatus[M any](batch Batch[M]) bool {
	switch batch.Status {
	case StatusReady, StatusEventual, StatusPending, StatusDegraded:
		return true
	case StatusUnavailable:
		return len(batch.Documents) == 0 && !batch.Truncated
	default:
		return false
	}
}
