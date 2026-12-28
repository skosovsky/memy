package ragy_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/skosovsky/ragy/retrieval"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/conformance"
	memyragy "github.com/skosovsky/memy/integration/consumer/ragy"
)

const (
	fixtureScale = "fixture/v1"
	indexText    = "INDEX TEXT MUST NOT LEAVE"
)

// meta is index metadata of this consumer: memy types do not appear in it.
type meta struct {
	Tenant, Record string
	Version        uint64
}

type documents = []retrieval.Document[meta]

func scope() memy.Scope { return memy.Scope{Tenant: "t", Namespace: "n", Subject: "s"} }

func document(id string, rank int) retrieval.Document[meta] {
	return retrieval.Document[meta]{
		ID: "chunk-" + id, Content: indexText, Rank: rank, Meta: meta{Tenant: "t", Record: id, Version: 1},
	}
}

func scored(d retrieval.Document[meta], value float64) retrieval.Document[meta] {
	d.ScoreState, d.ScoreSemantics, d.Score = retrieval.ScorePresent, fixtureScale, value
	return d
}

func reference(d retrieval.Document[meta]) (memyragy.Reference, error) {
	return memyragy.Reference{
		Scope: memy.Scope{Tenant: d.Meta.Tenant, Namespace: "n", Subject: "s"},
		Ref:   memy.RevisionRef{RecordID: d.Meta.Record, Revision: memy.Version(d.Meta.Version)},
	}, nil
}

func config(batch memyragy.Batch[meta]) memyragy.Config[string, meta] {
	if batch.Status == "" {
		batch.Status = memyragy.StatusReady
	}
	return memyragy.Config[string, meta]{
		Backend: "rag", Scale: fixtureScale, Reference: reference, Rank: memyragy.ReciprocalRank,
		Retrieve: func(context.Context, memy.Scope, string, int) (memyragy.Batch[meta], error) { return batch, nil },
	}
}

func search(t *testing.T, config memyragy.Config[string, meta]) memyragy.Search[string, meta] {
	t.Helper()
	adapter, err := memyragy.New(config)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func refused(t *testing.T, got memy.SearchResult, err, want error) {
	t.Helper()
	if !errors.Is(err, want) || !reflect.DeepEqual(got, memy.SearchResult{}) {
		t.Fatalf("result=%+v err=%v, want %v", got, err, want)
	}
	if strings.Contains(err.Error(), indexText) {
		t.Fatalf("error quotes the index: %v", err)
	}
}

func TestRankOnlyVersusObservedZero(t *testing.T) {
	// Arrange.
	docs := documents{document("a", 1), scored(document("b", 2), 0)}
	adapter := search(t, config(memyragy.Batch[meta]{Documents: docs}))
	// Act.
	got, err := adapter.Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 2})
	docs[1].ScoreSemantics = "other"
	other, otherErr := adapter.Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 2})
	// Assert.
	want := []memy.Candidate{
		{
			RecordID: "a", Revision: 1, Score: memy.ScoreOf(1),
			Signals: []memy.SearchSignal{{Backend: "rag", Rank: 1, Score: memy.Score{}}},
		},
		{
			RecordID: "b", Revision: 1, Score: memy.ScoreOf(.5),
			Signals: []memy.SearchSignal{{Backend: "rag", Rank: 2, Score: memy.ScoreOf(0)}},
		},
	}
	if err != nil || !reflect.DeepEqual(got.Candidates, want) || got.CandidatesTruncated {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	refused(t, other, otherErr, memy.ErrUnsupported)
}

// The two consumers rank the same evidence by different rules of their own.
func TestHostRankingKeepsNativeEvidence(t *testing.T) {
	docs := documents{document("a", 1), scored(document("b", 2), 0.25), scored(document("c", 3), 0)}
	failure := errors.New("host rule failed")
	for name, test := range map[string]struct {
		rank func(memy.SearchSignal) (memy.Score, error)
		want []memy.Score
		err  error
	}{
		"reciprocal rank": {
			memyragy.ReciprocalRank, []memy.Score{memy.ScoreOf(1), memy.ScoreOf(.5), memy.ScoreOf(1. / 3)}, nil,
		},
		"measured score": {memyragy.MeasuredScore, []memy.Score{{}, memy.ScoreOf(.25), memy.ScoreOf(0)}, nil},
		"changed signal": {func(signal memy.SearchSignal) (memy.Score, error) {
			signal.Score = memy.ScoreOf(9)
			return signal.Score, nil
		}, []memy.Score{memy.ScoreOf(9), memy.ScoreOf(9), memy.ScoreOf(9)}, nil},
		"failed rule": {func(memy.SearchSignal) (memy.Score, error) { return memy.Score{}, failure }, nil, failure},
		"not a number": {func(memy.SearchSignal) (memy.Score, error) {
			return memy.ScoreOf(math.NaN()), nil
		}, nil, memy.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			host := config(memyragy.Batch[meta]{Documents: docs})
			host.Rank = test.rank
			// Act.
			got, err := search(t, host).Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 3})
			// Assert.
			if test.err != nil {
				refused(t, got, err, test.err)
				return
			}
			if err != nil || len(got.Candidates) != 3 {
				t.Fatalf("result=%+v err=%v", got, err)
			}
			for i, native := range []memy.Score{{}, memy.ScoreOf(.25), memy.ScoreOf(0)} {
				signal := memy.SearchSignal{Backend: "rag", Rank: i + 1, Score: native}
				if got.Candidates[i].Score != test.want[i] || got.Candidates[i].Signals[0] != signal {
					t.Fatalf("candidate %d = %+v", i, got.Candidates[i])
				}
			}
		})
	}
}

func TestTruncationComesBeforeRanking(t *testing.T) {
	// Arrange: the backend lists b first although a has the better rank.
	docs := documents{document("b", 2), document("a", 1)}
	limit := 0
	host := config(memyragy.Batch[meta]{})
	host.Retrieve = func(_ context.Context, _ memy.Scope, _ string, n int) (memyragy.Batch[meta], error) {
		limit = n
		return memyragy.Batch[meta]{Documents: docs, Status: memyragy.StatusEventual}, nil
	}
	// Act.
	got, err := search(t, host).Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 1})
	// Assert.
	if err != nil || limit != 1 || len(got.Candidates) != 1 || got.Candidates[0].RecordID != "b" ||
		got.Candidates[0].Signals[0].Rank != 2 || !got.CandidatesTruncated {
		t.Fatalf("limit=%d result=%+v err=%v", limit, got, err)
	}
	if got.Coverage[0] != (memy.Coverage{Backend: "rag", Status: "eventual", MinimumSatisfied: false}) {
		t.Fatalf("coverage=%+v", got.Coverage)
	}
}

func TestReportedTruncationAndMissingRankAreKept(t *testing.T) {
	// Arrange.
	docs := documents{document("b", 0), document("a", 0)}
	adapter := search(t, config(memyragy.Batch[meta]{Documents: docs, Truncated: true}))
	// Act.
	got, err := adapter.Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 5})
	// Assert: a document without a rank takes its place in the answer.
	if err != nil || !got.CandidatesTruncated || got.Candidates[0].Signals[0].Rank != 1 ||
		got.Candidates[1].Signals[0].Rank != 2 {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestDamagedAnswerIsRefusedWhole(t *testing.T) {
	failure := errors.New("no identity")
	for name, test := range map[string]struct {
		edit func(*memyragy.Config[string, meta], *memyragy.Batch[meta])
		want error
	}{
		"foreign scope": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[1].Meta.Tenant = "other"
		}, memy.ErrScopeViolation},
		"foreign document beyond the limit": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[2].Meta.Tenant = "other"
		}, memy.ErrScopeViolation},
		"not a number": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[1].Score = math.NaN()
		}, memy.ErrInvalid},
		"infinite": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[1].Score = math.Inf(1)
		}, memy.ErrInvalid},
		"score without a scale": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[1].ScoreSemantics = ""
		}, memy.ErrInvalid},
		"undeclared number": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[0].Score = 0.5
		}, memy.ErrInvalid},
		"negative rank": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[0].Rank = -1
		}, memy.ErrInvalid},
		"derived score": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[1].ScoreState = retrieval.ScoreNormalized
		}, memy.ErrUnsupported},
		"scale is not chosen": {func(c *memyragy.Config[string, meta], _ *memyragy.Batch[meta]) {
			c.Scale = ""
		}, memy.ErrUnsupported},
		"no revision": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[0].Meta.Version = 0
		}, memy.ErrInvalid},
		"no record": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[0].Meta.Record = ""
		}, memy.ErrInvalid},
		"repeated revision": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) {
			b.Documents[1].Meta = b.Documents[0].Meta
		}, memy.ErrInvalid},
		"failed identity": {func(c *memyragy.Config[string, meta], _ *memyragy.Batch[meta]) {
			c.Reference = func(retrieval.Document[meta]) (memyragy.Reference, error) {
				return memyragy.Reference{}, failure
			}
		}, failure},
		"unknown status":   {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) { b.Status = "ok" }, memy.ErrInvalid},
		"unavailable data": {func(_ *memyragy.Config[string, meta], b *memyragy.Batch[meta]) { b.Status = "unavailable" }, memy.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange: without the edit the same answer is accepted.
			answer := func() memyragy.Batch[meta] {
				return memyragy.Batch[meta]{
					Documents: documents{document("a", 1), scored(document("b", 2), 0), document("c", 3)},
					Status:    memyragy.StatusReady,
				}
			}
			options := memy.SearchOptions{MaxCandidates: 2}
			if _, err := search(t, config(answer())).Search(t.Context(), scope(), "q", options); err != nil {
				t.Fatal(err)
			}
			batch := answer()
			host := config(batch)
			test.edit(&host, &batch)
			host.Retrieve = config(batch).Retrieve
			// Act.
			got, err := search(t, host).Search(t.Context(), scope(), "q", options)
			// Assert.
			refused(t, got, err, test.want)
		})
	}
}

func TestInvalidCallNeverReachesTheBackend(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, test := range map[string]struct {
		ctx     context.Context
		scope   memy.Scope
		options memy.SearchOptions
		want    error
	}{
		"canceled": {canceled, scope(), memy.SearchOptions{MaxCandidates: 1}, context.Canceled},
		"no scope": {t.Context(), memy.Scope{}, memy.SearchOptions{MaxCandidates: 1}, memy.ErrInvalid},
		"no limit": {t.Context(), scope(), memy.SearchOptions{}, memy.ErrInvalid},
		"over the limit": {
			t.Context(), scope(), memy.SearchOptions{MaxCandidates: memy.MaxSearchCandidates + 1}, memy.ErrInvalid,
		},
		"minimum": {t.Context(), scope(), memy.SearchOptions{
			MaxCandidates: 1, Minimum: &memy.VisibilityToken{Scope: scope(), RecordID: "a", Revision: 1},
		}, memy.ErrUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			calls := 0
			host := config(memyragy.Batch[meta]{})
			host.Retrieve = func(context.Context, memy.Scope, string, int) (memyragy.Batch[meta], error) {
				calls++
				return memyragy.Batch[meta]{Status: memyragy.StatusReady}, nil
			}
			// Act.
			got, err := search(t, host).Search(test.ctx, test.scope, "q", test.options)
			// Assert.
			refused(t, got, err, test.want)
			if calls != 0 {
				t.Fatalf("backend calls=%d", calls)
			}
		})
	}
}

// stopping cancels inside the callback named by stage. The callback ignores that and
// returns no error, only a usual or a worthless value.
type stopping struct {
	stage          string
	worthless      bool
	cancel         context.CancelFunc
	mapped, ranked int
}

func (s *stopping) spoil(stage string) bool {
	if stage != s.stage {
		return false
	}
	s.cancel()
	return s.worthless
}

func (s *stopping) retrieve(context.Context, memy.Scope, string, int) (memyragy.Batch[meta], error) {
	if s.spoil("retrieve") {
		return memyragy.Batch[meta]{}, nil
	}
	return memyragy.Batch[meta]{
		Documents: documents{document("a", 1), document("b", 2)}, Status: memyragy.StatusReady,
	}, nil
}

func (s *stopping) reference(d retrieval.Document[meta]) (memyragy.Reference, error) {
	s.mapped++
	if s.spoil("reference") {
		return memyragy.Reference{}, nil
	}
	return reference(d)
}

func (s *stopping) rank(signal memy.SearchSignal) (memy.Score, error) {
	s.ranked++
	if s.spoil(fmt.Sprintf("rank %d", s.ranked)) {
		return memy.ScoreOf(math.NaN()), nil
	}
	return memyragy.ReciprocalRank(signal)
}

func TestCancellationInsideEveryCallback(t *testing.T) {
	for _, test := range []struct {
		stage          string
		mapped, ranked int
	}{{"retrieve", 0, 0}, {"reference", 1, 0}, {"rank 1", 2, 1}, {"rank 2", 2, 2}} {
		for _, worthless := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, worthless value %v", test.stage, worthless), func(t *testing.T) {
				// Arrange.
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stop := &stopping{stage: test.stage, worthless: worthless, cancel: cancel}
				host := config(memyragy.Batch[meta]{})
				host.Retrieve, host.Reference, host.Rank = stop.retrieve, stop.reference, stop.rank
				// Act.
				got, err := search(t, host).Search(ctx, scope(), "q", memy.SearchOptions{MaxCandidates: 2})
				// Assert: no later callback runs, and the value is not judged.
				refused(t, got, err, context.Canceled)
				if stop.mapped != test.mapped || stop.ranked != test.ranked {
					t.Fatalf("mapped=%d ranked=%d", stop.mapped, stop.ranked)
				}
			})
		}
	}
}

func TestIncompleteConfigIsRefused(t *testing.T) {
	for name, edit := range map[string]func(*memyragy.Config[string, meta]){
		"backend":   func(c *memyragy.Config[string, meta]) { c.Backend = "" },
		"retrieve":  func(c *memyragy.Config[string, meta]) { c.Retrieve = nil },
		"reference": func(c *memyragy.Config[string, meta]) { c.Reference = nil },
		"rank":      func(c *memyragy.Config[string, meta]) { c.Rank = nil },
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			host := config(memyragy.Batch[meta]{})
			edit(&host)
			// Act.
			adapter, err := memyragy.New(host)
			got, searchErr := adapter.Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 1})
			// Assert.
			if !errors.Is(err, memy.ErrInvalid) {
				t.Fatal(err)
			}
			refused(t, got, searchErr, memy.ErrInvalid)
		})
	}
	if _, err := memyragy.ReciprocalRank(memy.SearchSignal{}); !errors.Is(err, memy.ErrInvalid) {
		t.Fatal(err)
	}
}

// index is a host backend with publication lag for the reusable suite.
type index struct {
	mu      sync.Mutex
	staged  map[memy.VisibilityToken]memy.Score
	visible []memy.VisibilityToken
	failure error
}

func (i *index) retrieve(
	_ context.Context,
	s memy.Scope,
	_ string,
	limit int,
) (memyragy.Batch[memy.VisibilityToken], error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.failure != nil {
		return memyragy.Batch[memy.VisibilityToken]{}, i.failure
	}
	batch := memyragy.Batch[memy.VisibilityToken]{Status: memyragy.StatusEventual}
	for _, token := range i.visible {
		if token.Scope != s {
			continue
		}
		if len(batch.Documents) == limit {
			batch.Truncated = true
			break
		}
		d := retrieval.Document[memy.VisibilityToken]{ID: token.RecordID, Content: indexText, Meta: token}
		if score := i.staged[token]; score.Present {
			d.ScoreState, d.ScoreSemantics, d.Score = retrieval.ScorePresent, fixtureScale, score.Value
		}
		batch.Documents = append(batch.Documents, d)
	}
	return batch, nil
}

func TestSearchConformance(t *testing.T) {
	conformance.SearchSuite(t, func(t *testing.T) conformance.SearchFixture[string] {
		backend := &index{staged: map[memy.VisibilityToken]memy.Score{}}
		adapter, err := memyragy.New(memyragy.Config[string, memy.VisibilityToken]{
			Backend: "rag", Scale: fixtureScale, Retrieve: backend.retrieve, Rank: memyragy.MeasuredScore,
			Reference: func(d retrieval.Document[memy.VisibilityToken]) (memyragy.Reference, error) {
				return memyragy.Reference{
					Scope: d.Meta.Scope, Ref: memy.RevisionRef{RecordID: d.Meta.RecordID, Revision: d.Meta.Revision},
				}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return conformance.SearchFixture[string]{
			Adapter: adapter, Query: "q",
			Seed: func(_ context.Context, s memy.Scope, c memy.Candidate) error {
				backend.staged[memy.VisibilityToken{Scope: s, RecordID: c.RecordID, Revision: c.Revision}] = c.Score
				return nil
			},
			Publish: func(_ context.Context, token memy.VisibilityToken) error {
				backend.visible = append(backend.visible, token)
				return nil
			},
			Fail: func(err error) { backend.failure = err },
		}
	})
}

func TestDroppedDocumentIsNeverRanked(t *testing.T) {
	// Arrange: the host rule fails for the document beyond the limit.
	host := config(memyragy.Batch[meta]{Documents: documents{document("b", 2), document("a", 1)}})
	var ranked []int
	host.Rank = func(signal memy.SearchSignal) (memy.Score, error) {
		ranked = append(ranked, signal.Rank)
		if signal.Rank == 1 {
			return memy.Score{}, errors.New("must not be called")
		}
		return memy.ScoreOf(1), nil
	}
	// Act.
	got, err := search(t, host).Search(t.Context(), scope(), "q", memy.SearchOptions{MaxCandidates: 1})
	// Assert.
	if err != nil || len(got.Candidates) != 1 || got.Candidates[0].RecordID != "b" || !got.CandidatesTruncated ||
		len(ranked) != 1 {
		t.Fatalf("got=%+v ranked=%v err=%v", got, ranked, err)
	}
}

func TestMinimumAcrossPublication(t *testing.T) {
	// Arrange. The host has committed revision 2 but the index may still serve 1.
	token := memy.VisibilityToken{Scope: scope(), RecordID: "a", Revision: 2}
	old := document("a", 1)
	current := old
	current.Meta.Version = 2
	for name, test := range map[string]struct {
		batch memyragy.Batch[meta]
		want  memy.Version
	}{
		"just written": {memyragy.Batch[meta]{Status: memyragy.StatusPending}, 0},
		"lagging":      {memyragy.Batch[meta]{Status: memyragy.StatusEventual, Documents: documents{old}}, 1},
		"published":    {memyragy.Batch[meta]{Status: memyragy.StatusReady, Documents: documents{current}}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := search(t, config(test.batch))
			other := scope()
			other.Subject = "other"
			options := memy.SearchOptions{MaxCandidates: 1}
			// Act.
			got, err := adapter.Search(t.Context(), scope(), "q", options)
			foreign, foreignErr := adapter.Search(t.Context(), other, "q", options)
			options.Minimum = &token
			strict, strictErr := adapter.Search(t.Context(), scope(), "q", options)
			// Assert.
			refused(t, strict, strictErr, memy.ErrUnsupported)
			if err != nil || adapter.Capabilities().Visibility || len(got.Coverage) != 1 ||
				got.Coverage[0].Status != test.batch.Status || got.Coverage[0].MinimumSatisfied ||
				len(got.Candidates) != len(test.batch.Documents) {
				t.Fatalf("got=%+v err=%v", got, err)
			}
			if test.want != 0 {
				refused(t, foreign, foreignErr, memy.ErrScopeViolation)
				if got.Candidates[0].Revision != test.want {
					t.Fatalf("got=%+v", got)
				}
			} else if foreignErr != nil || len(foreign.Candidates) != 0 {
				t.Fatalf("foreign=%+v err=%v", foreign, foreignErr)
			}
		})
	}
}
