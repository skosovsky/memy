package ragy_test

import (
	"context"
	"fmt"

	"github.com/skosovsky/ragy/retrieval"

	"github.com/skosovsky/memy"
	memyragy "github.com/skosovsky/memy/integration/consumer/ragy"
)

// note is the metadata of a host index.
type note struct {
	Record   string
	Revision memy.Version
	Scope    memy.Scope
}

// The host maps its own metadata and chooses the ranking rule. Here the canonical
// ID comes from the metadata, and candidates are ranked by the measured score.
func Example() {
	scope := memy.Scope{Tenant: "acme", Namespace: "notes", Subject: "user-1"}
	documents := []retrieval.Document[note]{
		{
			ID: "chunk-7", Content: "text that stays in the index", Meta: note{"language", 3, scope},
			Rank: 1, Score: 0.82, ScoreState: retrieval.ScorePresent, ScoreSemantics: "cosine/v1",
		},
		{
			ID: "chunk-2", Content: "text that stays in the index", Meta: note{"timezone", 1, scope},
			Rank: 2, Score: 0, ScoreState: retrieval.ScorePresent, ScoreSemantics: "cosine/v1",
		},
		{ID: "chunk-9", Meta: note{"city", 1, scope}, Rank: 3},
	}
	search, err := memyragy.New(memyragy.Config[string, note]{
		Backend: "vector",
		Scale:   "cosine/v1",
		Retrieve: func(ctx context.Context, _ memy.Scope, _ string, _ int) (memyragy.Batch[note], error) {
			// A real host asks its ragy retriever for this scope and checks the
			// access binding again after the answer.
			return memyragy.Batch[note]{Documents: documents, Status: memyragy.StatusReady}, ctx.Err()
		},
		Reference: func(d retrieval.Document[note]) (memyragy.Reference, error) {
			return memyragy.Reference{
				Scope: d.Meta.Scope, Ref: memy.RevisionRef{RecordID: d.Meta.Record, Revision: d.Meta.Revision},
			}, nil
		},
		Rank: memyragy.MeasuredScore,
	})
	if err != nil {
		fmt.Println(err)
		return
	}
	// Pass search to memy.Recall or memy.RecallProjected. This call only shows
	// what they receive.
	result, err := search.Search(context.Background(), scope, "query", memy.SearchOptions{MaxCandidates: 10})
	if err != nil {
		fmt.Println(err)
		return
	}
	for _, c := range result.Candidates {
		fmt.Println(c.RecordID, c.Revision, "measured:", c.Score.Present, c.Score.Value, "rank:", c.Signals[0].Rank)
	}
	// Output:
	// language 3 measured: true 0.82 rank: 1
	// timezone 1 measured: true 0 rank: 2
	// city 1 measured: false 0 rank: 3
}
