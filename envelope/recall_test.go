package envelope_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

type query struct{}

// ports returns every candidate from one backend and fails in the other.
type ports struct {
	refs []memy.RevisionRef
	fail bool
}

func (ports) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, BoundedCandidates: true}
}

func (p ports) Search(context.Context, memy.Scope, query, memy.SearchOptions) (memy.SearchResult, error) {
	if p.fail {
		return memy.SearchResult{
			Coverage: []memy.Coverage{{Backend: "down", Status: "unavailable"}},
		}, memy.ErrUnavailable
	}
	found := memy.SearchResult{
		Coverage:            []memy.Coverage{{Backend: "up", Status: "eventual"}},
		CandidatesTruncated: true,
	}
	for i, ref := range p.refs {
		found.Candidates = append(found.Candidates, memy.Candidate{
			RecordID: ref.RecordID, Revision: ref.Revision, Score: memy.ScoreOf(-float64(i) / 3),
			Signals: []memy.SearchSignal{{Backend: "up", Rank: i + 1}},
		})
	}
	return found, nil
}

type history struct {
	t      *testing.T
	engine *memy.Engine[map[string]any, *string, string]
	refs   []memy.RevisionRef
}

func (h *history) commit(
	id string,
	expected memy.Version,
	mode memy.ReconcileMode,
	related, lineage []memy.RevisionRef,
) {
	h.t.Helper()
	link := "https://example.test/?a=<1>&b=\u2028"
	step := id + string(mode)
	p, err := h.engine.Remember(h.t.Context(), "host", scope(), "remember-"+step, "assist",
		memy.Suggestion[map[string]any, *string]{
			Payload: map[string]any{
				"text":   "<" + id + ">",
				"number": json.Number("1.50"),
				"none":   nil,
				"list":   []any{},
			},
			Sources: []memy.Source[*string]{
				{ID: "link", Revision: "1", Reference: &link}, {ID: "none", Revision: "1", Reference: nil},
			},
			Extractor:  "host",
			Evidence:   "строка \"quoted\"",
			Lineage:    lineage,
			Losses:     []string{""},
			ObservedAt: time.Now().In(time.FixedZone("", 7*3600)),
			ExpiresAt:  time.Now().Add(time.Hour).In(time.FixedZone("", 7*3600)),
		})
	if err != nil {
		h.t.Fatal(err)
	}
	accepted, err := h.engine.Accept(h.t.Context(), "host", scope(), p.ID, p.Digest, p.Revision, "assist")
	if err != nil {
		h.t.Fatal(err)
	}
	receipt, err := h.engine.Commit(h.t.Context(), "host", scope(), "assist", memy.CommitRequest{
		OperationID: "commit-" + step, ProposalID: p.ID, Acceptance: accepted, RecordID: id, Expected: expected,
		Reconcile: memy.Reconciliation{Mode: mode, Related: related, PolicyVersion: "resolver", Basis: "reviewed"},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.refs = append(h.refs, memy.RevisionRef{RecordID: receipt.RecordID, Revision: receipt.Revision})
}

func newHistory(t *testing.T) *history {
	t.Helper()
	policy := reference.NewPolicy(func(a string) string { return a })
	policy.Grant("host", scope(), "policy", memy.ActionPropose, memy.ActionAccept, memy.ActionCommit, memy.ActionRead)
	sources := reference.NewRegistry[*string](memy.JSONCodec[*string]{})
	link := "https://example.test/?a=<1>&b=\u2028"
	for _, source := range []memy.Source[*string]{
		{ID: "link", Revision: "1", Reference: &link}, {ID: "none", Revision: "1", Reference: nil},
	} {
		if err := sources.Put(scope(), source); err != nil {
			t.Fatal(err)
		}
	}
	engine, err := memy.New(memy.Config[map[string]any, *string, string]{
		Store: memory.New(), Authority: policy, Sources: sources, Clock: reference.NewClock(time.Now()),
		Retention:    reference.Retain[map[string]any]{Version: "retain"},
		PayloadCodec: memy.JSONCodec[map[string]any]{}, ReferenceCodec: memy.JSONCodec[*string]{},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &history{t: t, engine: engine}
	h.commit("base", 0, memy.Append, nil, nil)
	h.commit("derived", 0, memy.Append, h.refs[:1], h.refs[:1])
	h.commit("old", 0, memy.Append, nil, nil)
	h.commit("new", 0, memy.Supersede, h.refs[2:3], nil)
	h.commit("claim", 0, memy.Conflict, h.refs[3:4], nil)
	h.commit("base2", 0, memy.Append, nil, nil)
	h.commit("base2", 1, memy.Supersede, h.refs[:1], nil)
	return h
}

func (h *history) recall(limit int, budget uint64) memy.ProjectedRecallResult[map[string]any, *string] {
	h.t.Helper()
	search := reference.Composite[query]{
		Backends: []reference.Backend[query]{
			{ID: "up", Search: ports{refs: h.refs}}, {ID: "down", Search: ports{fail: true}},
		},
		RRF: reference.RRFConfig{K: 60}, AllowDegraded: true,
	}
	var packing *memy.ProjectionBudget[map[string]any, *string]
	if budget != 0 {
		packing = &memy.ProjectionBudget[map[string]any, *string]{
			Max:    budget,
			Codec:  memy.JSONCodec[map[string]any]{},
			Policy: reference.JSONPacking[map[string]any, *string]{},
		}
	}
	value, err := memy.RecallProjected(h.t.Context(), h.engine, "host", scope(), query{}, search,
		memy.ScoreRanker[map[string]any, *string]{},
		memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: "assist", IncludeConflicts: true, IncludeUnknown: true},
			Search: memy.SearchOptions{MaxCandidates: 10}, Limit: limit,
		},
		reference.ProjectorFunc[map[string]any, *string, map[string]any]{
			PolicyVersion: "copy",
			Apply: func(_ context.Context, r memy.Record[map[string]any, *string]) (map[string]any, error) {
				return r.Payload, nil
			},
		}, packing)
	if err != nil {
		h.t.Fatal(err)
	}
	return value
}

// Whatever RecallProjected returns must be storable without an edit.
func TestEveryProjectedRecallRoundTrips(t *testing.T) {
	// Arrange.
	h := newHistory(t)
	values := make([]memy.ProjectedRecallResult[map[string]any, *string], 0, 15)
	omitted, dropped, conflicts := 0, 0, 0
	for _, limit := range []int{1, 3, 10} {
		for _, budget := range []uint64{0, 1000, 1500, 2500, 5000} {
			value := h.recall(limit, budget)
			values = append(values, value)
			omitted += len(value.Omissions)
			dropped += value.Progress.RankingOmitted
			if slices.ContainsFunc(value.Projections, func(p memy.Projection[map[string]any, *string]) bool {
				return p.State == memy.Conflicted
			}) {
				conflicts++
			}
		}
	}
	if omitted == 0 || conflicts == 0 || dropped == 0 {
		t.Fatalf("too simple: omitted=%d conflicts=%d dropped=%d", omitted, conflicts, dropped)
	}
	for _, value := range values {
		want, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		// Act.
		body, err := envelope.PrepareJSON(scope(), value, len(want))
		if err != nil {
			t.Fatalf("%v\n%s", err, want)
		}
		got, err := envelope.ValidateJSON[map[string]any, *string](scope(), body.Lineage, body.Data, len(want))
		// Assert.
		again, marshalErr := json.Marshal(got)
		if err != nil || marshalErr != nil || !slices.Equal(body.Data, want) || !slices.Equal(again, want) ||
			len(body.Lineage) != len(value.Projections)+len(value.Omissions) {
			t.Fatalf("err=%v body=%s", err, body.Data)
		}
	}
}
