package reference

import (
	"context"

	"github.com/skosovsky/memy"
)

// Contribution opens the internal addend of a fused score to the tests.
type Contribution struct {
	Backend         string
	Source          int
	Position        int
	Weight, K, Term float64
}

// Explanation describes one delivered projection. Final is the score of the
// host ranker, it does not have to equal the sum of the terms.
type Explanation struct {
	Ref   memy.RevisionRef
	Final memy.Score
	Terms []Contribution
}

// Traced is a prototype of local diagnostics for one search call.
type Traced[Q any] struct {
	Composite Composite[Q]
	terms     map[memy.RevisionRef][]Contribution
}

func (t *Traced[Q]) Capabilities() memy.SearchCapabilities { return t.Composite.Capabilities() }

func (t *Traced[Q]) Search(
	ctx context.Context, scope memy.Scope, query Q, options memy.SearchOptions,
) (memy.SearchResult, error) {
	t.terms = make(map[memy.RevisionRef][]Contribution)
	return t.Composite.search(ctx, scope, query, options, func(c contribution) {
		t.terms[c.ref] = append(t.terms[c.ref], Contribution{
			Backend: c.backend, Source: c.source, Position: c.position, Weight: c.weight, K: c.k, Term: c.term,
		})
	})
}

// Explain answers only for projections that passed the last canonical check and
// fit into the budget. Everything else that the search returned is discarded.
func Explain[Q, O, R any](t *Traced[Q], result memy.ProjectedRecallResult[O, R]) []Explanation {
	all := make([]Explanation, 0, len(result.Projections))
	for _, p := range result.Projections {
		ref := memy.RevisionRef{RecordID: p.RecordID, Revision: p.Revision}
		all = append(all, Explanation{Ref: ref, Final: p.Retrieval.Score, Terms: t.terms[ref]})
	}
	t.terms = nil
	return all
}
