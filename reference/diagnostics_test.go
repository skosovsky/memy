package reference_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

const reader = "reader"

// statement is a fact about one party. To makes it a link to another party.
type statement struct {
	Party string `json:"party"`
	To    string `json:"to,omitempty"`
	Text  string `json:"text"`
}

type (
	found = memy.ProjectedRecallResult[statement, string]
	rated = memy.Ranked[statement, string]
)

// shelf is a small canonical memory with one source per record.
type shelf struct {
	engine  *memy.Engine[statement, string, string]
	policy  *reference.Policy[string]
	sources *reference.Registry[string]
	scope   memy.Scope
}

func newShelf(t testing.TB, sinks ...memy.Sink) shelf {
	t.Helper()
	return openShelf(t, memory.New(), sinks...)
}

func openShelf(t testing.TB, store memy.Store, sinks ...memy.Sink) shelf {
	t.Helper()
	s := shelf{
		policy:  reference.NewPolicy(func(actor string) string { return actor }),
		sources: reference.NewRegistry(memy.JSONCodec[string]{}),
		scope:   memy.Scope{Tenant: "bureau", Namespace: "parties", Subject: "case-1"},
	}
	engine, err := memy.New(memy.Config[statement, string, string]{
		Store: store, Authority: s.policy, Sources: s.sources,
		Clock:          reference.NewClock(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)),
		Retention:      reference.Retain[statement]{Version: "retention/v1"},
		PayloadCodec:   memy.JSONCodec[statement]{},
		ReferenceCodec: memy.JSONCodec[string]{},
		Sinks:          sinks,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	s.engine = engine
	s.policy.Grant(reader, s.scope, "rights/v1", memy.ActionRead, memy.ActionPropose, memy.ActionAccept,
		memy.ActionCommit, memy.ActionForget)
	return s
}

func (s shelf) put(t testing.TB, id string, payload statement) memy.RevisionRef {
	t.Helper()
	return s.write(t, id, id, payload, 0)
}

// correct replaces the first revision of a record.
func (s shelf) correct(t testing.TB, id string, payload statement) {
	t.Helper()
	s.write(t, id+"-corrected", id, payload, 1)
}

func (s shelf) write(
	t testing.TB, name, id string, payload statement, previous memy.Version, lineage ...memy.RevisionRef,
) memy.RevisionRef {
	t.Helper()
	source := memy.Source[string]{ID: "source-" + name, Revision: "1", Reference: "file://" + name}
	if err := s.sources.Put(s.scope, source); err != nil {
		t.Fatal(err)
	}
	p, err := s.engine.Remember(
		t.Context(),
		reader,
		s.scope,
		"remember-"+name,
		"review",
		memy.Suggestion[statement, string]{
			Payload: payload, Sources: []memy.Source[string]{source}, Evidence: "a document", Extractor: "manual/v1",
			ObservedAt: time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC), Lineage: lineage,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := s.engine.Accept(t.Context(), reader, s.scope, p.ID, p.Digest, p.Revision, "review")
	if err != nil {
		t.Fatal(err)
	}
	reconcile := memy.Reconciliation{Mode: memy.Append, PolicyVersion: "append/v1", Basis: "a new fact"}
	if previous != 0 {
		reconcile.Mode, reconcile.Related = memy.Supersede, []memy.RevisionRef{{RecordID: id, Revision: previous}}
	}
	receipt, err := s.engine.Commit(t.Context(), reader, s.scope, "review", memy.CommitRequest{
		OperationID: "commit-" + name, ProposalID: p.ID, Acceptance: accepted, RecordID: id,
		Expected: previous, Reconcile: reconcile,
	})
	if err != nil {
		t.Fatal(err)
	}
	return memy.RevisionRef{RecordID: receipt.RecordID, Revision: receipt.Revision}
}

func (s shelf) forget(t testing.TB, source string) {
	t.Helper()
	receipt, err := s.engine.Forget(t.Context(), reader, s.scope, "review", memy.ForgetRequest{
		OperationID: "forget-" + source, Selector: memy.Selector{Kind: memy.SelectSource, ID: source},
		Reason: "withdrawn", PolicyVersion: "deletion/v1", Limit: 64, MaxBytes: 1 << 20,
	})
	if err != nil || receipt.State != memy.PurgeComplete {
		t.Fatalf("%+v %v", receipt, err)
	}
}

func recall[Q any](
	ctx context.Context, s shelf, query Q, search memy.Search[Q], ranker memy.Ranker[statement, string],
	maximum int, limit uint64,
) (found, error) {
	return memy.RecallProjected(ctx, s.engine, reader, s.scope, query, search, ranker, memy.RecallOptions{
		Read: memy.ReadOptions{Purpose: "review"}, Search: memy.SearchOptions{MaxCandidates: maximum}, Limit: maximum,
	}, reference.ProjectorFunc[statement, string, statement]{
		PolicyVersion: "show/v1",
		Apply: func(_ context.Context, r memy.Record[statement, string]) (statement, error) {
			return r.Payload, nil
		},
	}, &memy.ProjectionBudget[statement, string]{
		Max: limit, Codec: memy.JSONCodec[statement]{}, Policy: reference.JSONPacking[statement, string]{},
	})
}

// scoreless returns candidates without any native score or position.
type scoreless struct {
	id  string
	ids []string
}

func (scoreless) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, Visibility: true, BoundedCandidates: true}
}

func (s scoreless) Search(context.Context, memy.Scope, int, memy.SearchOptions) (memy.SearchResult, error) {
	result := memy.SearchResult{Coverage: []memy.Coverage{{Backend: s.id, Status: "ready"}}}
	for _, id := range s.ids {
		result.Candidates = append(result.Candidates, memy.Candidate{RecordID: id, Revision: 1})
	}
	return result, nil
}

func ref(id string) memy.RevisionRef { return memy.RevisionRef{RecordID: id, Revision: 1} }

func TestContributionsOfFusion(t *testing.T) {
	// Arrange.
	s := newShelf(t)
	s.put(t, "a", statement{Text: "first"})
	s.put(t, "b", statement{Text: "second"})
	sparse := backend("sparse", candidate("a", 10000), candidate("a", -10000), candidate("b", 9000))
	dense := backend("dense", candidate("b", .01), candidate("a", .001))
	plain := reference.Backend[int]{ID: "plain", Search: scoreless{id: "plain", ids: []string{"b", "b", "a"}}}
	term := func(backend string, source, position int, weight float64) reference.Contribution {
		return reference.Contribution{
			Backend: backend, Source: source, Position: position, Weight: weight, K: 60,
			Term: weight / (60 + float64(position)),
		}
	}
	for name, c := range map[string]struct {
		backends []reference.Backend[int]
		weights  map[string]float64
		want     map[string][]reference.Contribution
		sum      float64
	}{
		"sparse first": {[]reference.Backend[int]{sparse, dense}, nil, map[string][]reference.Contribution{
			"a": {term("dense", 2, 2, 1), term("sparse", 1, 1, 1)}, "b": {term("dense", 1, 1, 1), term("sparse", 3, 2, 1)},
		}, 1.0/61 + 1.0/62},
		"dense first": {[]reference.Backend[int]{dense, sparse}, nil, map[string][]reference.Contribution{
			"a": {term("dense", 2, 2, 1), term("sparse", 1, 1, 1)}, "b": {term("dense", 1, 1, 1), term("sparse", 3, 2, 1)},
		}, 1.0/61 + 1.0/62},
		"weights": {[]reference.Backend[int]{sparse, dense}, map[string]float64{"sparse": 3}, map[string][]reference.Contribution{
			"a": {term("dense", 2, 2, 1), term("sparse", 1, 1, 3)}, "b": {term("dense", 1, 1, 1), term("sparse", 3, 2, 3)},
		}, 0},
		"no native position": {[]reference.Backend[int]{plain, dense}, nil, map[string][]reference.Contribution{
			"a": {term("dense", 2, 2, 1), term("plain", 0, 2, 1)}, "b": {term("dense", 1, 1, 1), term("plain", 0, 1, 1)},
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			traced := &reference.Traced[int]{Composite: reference.Composite[int]{
				Backends: c.backends, RRF: reference.RRFConfig{K: 60, Weights: c.weights},
			}}
			// Act.
			result, err := recall(t.Context(), s, 0, traced, memy.ScoreRanker[statement, string]{}, 3, 1<<14)
			if err != nil {
				t.Fatal(err)
			}
			// Assert.
			explained := reference.Explain(traced, result)
			if len(explained) != 2 {
				t.Fatalf("%+v", explained)
			}
			for i, e := range explained {
				checkTerms(t, e, c.want[e.Ref.RecordID], c.sum)
				for _, signal := range result.Projections[i].Retrieval.Signals {
					if signal.Backend == "plain" && signal.Score.Present {
						t.Fatalf("a native score was invented: %+v", signal)
					}
				}
			}
		})
	}
}

// checkTerms compares the sum with the final score and with a known value, if any.
func checkTerms(t *testing.T, got reference.Explanation, want []reference.Contribution, known float64) {
	t.Helper()
	sum := 0.0
	for _, part := range got.Terms {
		sum += part.Term
	}
	if !reflect.DeepEqual(got.Terms, want) || math.Abs(sum-got.Final.Value) > 1e-15 {
		t.Fatalf("%+v, sum %v", got, sum)
	}
	if known != 0 && math.Abs(sum-known) > 1e-15 {
		t.Fatalf("sum %v, expected %v", sum, known)
	}
}

// reversed replaces the order and the scores of the fusion.
type reversed struct{ drop string }

func (r reversed) Rank(_ context.Context, records []rated) ([]rated, error) {
	records = slices.DeleteFunc(slices.Clone(records), func(v rated) bool { return v.Record.ID == r.drop })
	slices.SortFunc(records, func(a, b rated) int { return strings.Compare(b.Record.ID, a.Record.ID) })
	for i := range records {
		records[i].Score, records[i].Explanation = memy.ScoreOf(float64(100-i)), "reversed"
	}
	return records, nil
}

func TestDiagnosticsShowOnlyDelivered(t *testing.T) {
	// Arrange: one record of each fate.
	s := newShelf(t)
	for id, text := range map[string]string{
		"a": "delivered", "b": "delivered", "dropped": "by the host", "long": strings.Repeat("long ", 400), "revoked": "secret",
	} {
		s.put(t, id, statement{Text: text})
	}
	s.forget(t, "source-revoked")
	ids := []string{"a", "b", "dropped", "long", "revoked", "never-existed"}
	composite := reference.Composite[int]{
		Backends: []reference.Backend[int]{
			{ID: "one", Search: scoreless{id: "one", ids: ids}}, {ID: "two", Search: scoreless{id: "two", ids: ids}},
		},
		RRF: reference.RRFConfig{K: 60},
	}
	traced := &reference.Traced[int]{Composite: composite}
	ranker := reversed{drop: "dropped"}
	// Act.
	plain, plainErr := recall(t.Context(), s, 0, composite, ranker, 6, 2500)
	result, err := recall(t.Context(), s, 0, traced, ranker, 6, 2500)
	if err != nil || plainErr != nil {
		t.Fatal(err, plainErr)
	}
	before, beforeErr := json.Marshal(plain)
	after, afterErr := json.Marshal(result)
	explained := reference.Explain(traced, result)
	// Assert: the body and its budget do not depend on diagnostics.
	if beforeErr != nil || afterErr != nil || string(before) != string(after) || plain.Budget != result.Budget {
		t.Fatalf("%s\n%s\n%+v %+v", before, after, plain.Budget, result.Budget)
	}
	if len(result.Omissions) != 1 || result.Omissions[0].Ref != ref("long") {
		t.Fatalf("%+v", result.Omissions)
	}
	// The terms explain the fusion, the final score belongs to the host.
	if len(explained) != 2 || explained[0].Ref != ref("b") || explained[1].Ref != ref("a") ||
		explained[0].Final != memy.ScoreOf(99) || explained[1].Final != memy.ScoreOf(98) ||
		len(explained[0].Terms) != 2 || explained[0].Terms[0].Term != 1.0/62 {
		t.Fatalf("%+v", explained)
	}
	text := fmt.Sprintf("%+v", explained)
	for _, hidden := range []string{"dropped", "long", "revoked", "never-existed"} {
		if strings.Contains(text, hidden) {
			t.Fatalf("diagnostics show %s: %s", hidden, text)
		}
	}
	if again := reference.Explain(traced, result); len(again[0].Terms) != 0 {
		t.Fatal("contributions outlived their delivery")
	}
}

// revoking withdraws a source between the search and the delivery.
type revoking struct{ withdraw func() }

func (r revoking) Rank(_ context.Context, records []rated) ([]rated, error) {
	r.withdraw()
	return records, nil
}

func TestDiagnosticsAfterLateWithdrawal(t *testing.T) {
	// Arrange.
	s := newShelf(t)
	s.put(t, "a", statement{Text: "withdrawn while ranking"})
	traced := &reference.Traced[int]{Composite: reference.Composite[int]{
		Backends: []reference.Backend[int]{{ID: "one", Search: scoreless{id: "one", ids: []string{"a"}}}},
		RRF:      reference.RRFConfig{K: 60},
	}}
	// Act.
	result, err := recall(t.Context(), s, 0, traced, revoking{func() { s.forget(t, "source-a") }}, 6, 2000)
	// Assert.
	if !errors.Is(err, memy.ErrStaleInput) || len(reference.Explain(traced, result)) != 0 {
		t.Fatalf("%+v %v", result, err)
	}
}

func BenchmarkFusionDiagnostics(b *testing.B) {
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("record-%03d", i)
	}
	composite := reference.Composite[int]{
		Backends: []reference.Backend[int]{
			{ID: "one", Search: scoreless{id: "one", ids: ids}}, {ID: "two", Search: scoreless{id: "two", ids: ids}},
		},
		RRF: reference.RRFConfig{K: 60},
	}
	for name, search := range map[string]memy.Search[int]{
		"off": composite, "on": &reference.Traced[int]{Composite: composite},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := search.Search(
					b.Context(),
					portScope(),
					0,
					memy.SearchOptions{MaxCandidates: 100},
				); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
