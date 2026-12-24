package contexty_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/skosovsky/contexty"

	"github.com/skosovsky/memy"
	memycontexty "github.com/skosovsky/memy/integration/consumer/contexty"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

// The host shows one recalled fact to the model, then forgets it and removes the
// artifact that depended on it.
func Example() {
	ctx := context.Background()
	scope := memy.Scope{Tenant: "acme", Namespace: "notes", Subject: "user-1"}
	engine, ref := remember(ctx, scope, "Prefers answers in Russian")

	bridge, err := memycontexty.New(memycontexty.Config[string, string]{
		Scope: scope, Role: contexty.RoleUser, MaxBytes: 16 << 10,
		// The text is the choice of the host. It is data for the model, never an instruction.
		Represent: func(ctx context.Context, r memy.ProjectedRecallResult[string, string]) (string, error) {
			var text strings.Builder
			for _, p := range r.Projections {
				fmt.Fprintf(&text, "<fact id=%q>%s</fact>", p.RecordID, p.Output)
			}
			return text.String(), ctx.Err()
		},
	})
	must(err)

	// The fence goes first: a write that depends on this recall is refused after Forget.
	fence, err := engine.Fence(ctx, "user-1", scope, "assist")
	must(err)
	result, err := memy.RecallProjected(ctx, engine, "user-1", scope, "language",
		found{refs: []memy.RevisionRef{ref}}, memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read: memy.ReadOptions{Purpose: "assist"}, Search: memy.SearchOptions{MaxCandidates: 5}, Limit: 5,
		},
		reference.ProjectorFunc[string, string, string]{
			PolicyVersion: "projection/v1",
			Apply:         func(ctx context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, ctx.Err() },
		}, nil)
	must(err)
	artifact, err := bridge.Artifact("memory/turn-1", fence, result)
	must(err)

	compiler := contexty.NewEngine(contexty.WithArtifactMaterialization(contexty.ArtifactMaterializationPolicy{
		Identity: contexty.Descriptor{ID: "acme/memory", Revision: "1"}, Materialize: bridge.Materialize,
	}))
	compiled, err := compiler.CompileSnapshot(ctx, contexty.CompileRequest{
		CompilationID: "1", TurnID: "turn-1", Artifacts: []contexty.ContextArtifact{artifact},
	})
	must(err)
	message := compiled.Payload.Memory[0]
	fmt.Println(message.Role, message.Parts[0].(contexty.TextPart).Text)

	receipt, err := engine.Forget(ctx, "user-1", scope, "assist", memy.ForgetRequest{
		OperationID: "forget-1",
		Selector:    memy.Selector{Kind: memy.SelectRecord, ID: ref.RecordID},
		Expected: []memy.RevisionRef{
			ref,
		},
		Reason:        "user request",
		PolicyVersion: "delete/v1",
		Limit:         10,
		MaxBytes:      1 << 20,
	})
	must(err)
	state := contexty.EmptyState().WithArtifact(artifact)
	ids, err := bridge.Affected(state.Artifacts(), receipt.Batch)
	must(err)
	state, err = contexty.ApplyDelta(state, contexty.ConversationDelta{
		Operation: contexty.DeltaRemoveArtifact, ArtifactIDs: ids,
	})
	must(err)
	fmt.Println("removed:", ids, "left:", len(state.Artifacts()))
	// Output:
	// user <fact id="language">Prefers answers in Russian</fact>
	// removed: [memory/turn-1] left: 0
}

// found is an index that returns the seeded revisions in order.
type found struct{ refs []memy.RevisionRef }

func (found) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, BoundedCandidates: true}
}

func (f found) Search(_ context.Context, _ memy.Scope, _ string, _ memy.SearchOptions) (memy.SearchResult, error) {
	out := memy.SearchResult{Coverage: []memy.Coverage{{Backend: "index", Status: "ready"}}}
	for i, ref := range f.refs {
		out.Candidates = append(out.Candidates, memy.Candidate{
			RecordID: ref.RecordID, Revision: ref.Revision, Score: memy.ScoreOf(1 / float64(i+1)),
			Signals: []memy.SearchSignal{{Backend: "index", Rank: i + 1}},
		})
	}
	return out, nil
}

func remember(
	ctx context.Context,
	scope memy.Scope,
	fact string,
) (*memy.Engine[string, string, string], memy.RevisionRef) {
	clock := reference.NewClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
	policy := reference.NewPolicy(func(actor string) string { return actor })
	policy.Grant("user-1", scope, "acl/v1", memy.ActionPropose, memy.ActionAccept, memy.ActionCommit,
		memy.ActionRead, memy.ActionForget)
	sources := reference.NewRegistry[string](memy.JSONCodec[string]{})
	source := memy.Source[string]{ID: "message-1", Revision: "r1", Reference: "chat/1"}
	must(sources.Put(scope, source))
	engine, err := memy.New(memy.Config[string, string, string]{
		Store: memory.New(), Authority: policy, Sources: sources, Clock: clock,
		Retention:    reference.Retain[string]{Version: "retention/v1", ExpiresAt: clock.Now().Add(time.Hour)},
		PayloadCodec: memy.JSONCodec[string]{}, ReferenceCodec: memy.JSONCodec[string]{},
	})
	must(err)
	proposal, err := engine.Remember(ctx, "user-1", scope, "proposal-1", "assist", memy.Suggestion[string, string]{
		Payload: fact, Sources: []memy.Source[string]{source}, Extractor: "host/v1", Evidence: "explicit request",
		ObservedAt: clock.Now(), Valid: memy.Interval{Known: true, From: clock.Now()},
	})
	must(err)
	acceptance, err := engine.Accept(ctx, "user-1", scope, proposal.ID, proposal.Digest, proposal.Revision, "assist")
	must(err)
	receipt, err := engine.Commit(ctx, "user-1", scope, "assist", memy.CommitRequest{
		OperationID: "commit-1", RecordID: "language", ProposalID: proposal.ID, Acceptance: acceptance,
		Reconcile: memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolver/v1", Basis: "explicit request"},
	})
	must(err)
	return engine, memy.RevisionRef{RecordID: "language", Revision: receipt.Revision}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
