//go:build integration

package compatibility_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/skosovsky/contexty"
	"github.com/skosovsky/ragy/retrieval"
	"github.com/skosovsky/toolsy"
	memorytool "github.com/skosovsky/toolsy/toolkits/memory"
	ragtool "github.com/skosovsky/toolsy/toolkits/rag"

	"github.com/skosovsky/memy"
	memyragy "github.com/skosovsky/memy/integration/consumer/ragy"
)

func TestIntegrationRagyToMemyScopedBoundedCancellation(t *testing.T) {
	// Arrange.
	s := memy.Scope{Tenant: "t", Namespace: "n", Subject: "s"}
	search := newSearch(t, index{
		{ID: "b", Rank: 2, Meta: meta{s, 2}},
		{ID: "a", Rank: 1, Meta: meta{s, 7}},
		{ID: "foreign", Meta: meta{memy.Scope{Tenant: "other"}, 1}},
	}.retrieve)
	// Act.
	out, err := search.Search(t.Context(), s, "q", memy.SearchOptions{MaxCandidates: 1})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled, canceledErr := search.Search(ctx, s, "q", memy.SearchOptions{MaxCandidates: 1})
	// Assert.
	if err != nil || len(out.Candidates) != 1 || out.Candidates[0].RecordID != "b" || out.Candidates[0].Revision != 2 ||
		out.Candidates[0].Signals[0].Score.Present || !out.CandidatesTruncated {
		t.Fatalf("%+v %v", out, err)
	}
	if !errors.Is(canceledErr, context.Canceled) || canceled.Candidates != nil {
		t.Fatalf("%+v %v", canceled, canceledErr)
	}
}

// The direct ragy to contexty path belongs to ragy. This only checks the pinned pair.
func TestIntegrationRagyArtifactToContexty(t *testing.T) {
	// Arrange.
	rs := retrieval.NewResultSet(
		[]retrieval.Document[meta]{{ID: "doc", Content: "quoted data", Rank: 3}},
		retrieval.DocumentIDResolver[meta]{},
	)
	// Act.
	r, err := (retrieval.DefaultArtifactRenderer[meta]{}).Render(
		t.Context(),
		retrieval.UnrestrictedRead(),
		rs,
		retrieval.ArtifactRenderOptions[meta]{
			Resource:  retrieval.RuneResource(1000),
			CloneMeta: func(m meta) (meta, error) { return m, nil },
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	a := contexty.NewRetrievalDocument("tenant/doc@1", contexty.TextPayload(r.RenderedText)).WithTurn("turn")
	a.SourceRefs = []contexty.SourceRef{{Namespace: "tenant", ID: "doc", CheckpointID: "1"}}
	n, _, err := (contexty.CompileRequest{TurnID: "turn", Artifacts: []contexty.ContextArtifact{a}}).Normalize()
	// Assert.
	if err != nil || len(n.Artifacts) != 1 || n.Artifacts[0].Payload.PlainText() != r.RenderedText ||
		r.Snippets[0].Rank != 3 {
		t.Fatalf("%+v %v", n, err)
	}
	n.Artifacts[0].SourceRefs[0].ID = "changed"
	if a.SourceRefs[0].ID != "doc" {
		t.Fatal("alias")
	}
}

func TestIntegrationMemyProjectionEnvelopeToContexty(t *testing.T) {
	// Arrange.
	c := newCanonical(t)
	ref := c.seed(t, "record", "knowledge")
	fence := c.fence(t)
	result, err := c.recall(
		t.Context(),
		newSearch(t, index{{ID: "record", Meta: meta{c.scope, ref.Revision}}}.retrieve))
	if err != nil {
		t.Fatal(err)
	}
	bridge := newBridge(t, c.scope, artifactLimit)
	artifact, err := bridge.Artifact("memory", fence, result)
	if err != nil {
		t.Fatal(err)
	}
	// Act: change a detached copy of the state.
	state := contexty.EmptyState().WithArtifact(artifact)
	detached := state.Artifacts()
	detached[0].Payload.Data[0] = 'x'
	_, damagedErr := bridge.Read(detached[0])
	read, err := bridge.Read(state.Artifacts()[0])
	// Assert.
	if err != nil || !errors.Is(damagedErr, memy.ErrSchema) || !slices.Equal(read.Lineage, []memy.RevisionRef{ref}) {
		t.Fatalf("read=%+v err=%v damaged=%v", read, err, damagedErr)
	}
	if p := read.Result.Projections[0]; p.Output != "knowledge" || p.Scope != c.scope || p.Trust != "data" ||
		p.AuthorityPolicyVersion != "auth/v1" {
		t.Fatalf("%+v", p)
	}
}

func TestIntegrationRecallSeparatesCoverageFromAbsence(t *testing.T) {
	// Arrange.
	c := newCanonical(t)
	ref := c.seed(t, "record", "knowledge")
	known := []document{{ID: "record", Content: "index text", Meta: meta{c.scope, ref.Revision}}}
	unseen := []document{{ID: "record", Content: "index text", Meta: meta{c.scope, ref.Revision + 1}}}
	for name, test := range map[string]struct {
		batch    memyragy.Batch[meta]
		found    int
		filtered int
		err      error
	}{
		"visible":            {memyragy.Batch[meta]{Documents: known, Status: memyragy.StatusReady}, 1, 0, nil},
		"empty":              {memyragy.Batch[meta]{Status: memyragy.StatusReady}, 0, 0, nil},
		"not indexed yet":    {memyragy.Batch[meta]{Status: memyragy.StatusPending}, 0, 0, nil},
		"unknown revision":   {memyragy.Batch[meta]{Documents: unseen, Status: memyragy.StatusEventual}, 0, 1, nil},
		"partly answered":    {memyragy.Batch[meta]{Documents: known, Status: memyragy.StatusDegraded}, 1, 0, nil},
		"backend is offline": {memyragy.Batch[meta]{Status: memyragy.StatusUnavailable}, 0, 0, memy.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			// Act.
			result, err := c.recall(t.Context(), newSearch(
				t,
				func(context.Context, memy.Scope, string, int) (memyragy.Batch[meta], error) { return test.batch, nil },
			))
			// Assert: the caller can tell every state apart, and no index text appears.
			if !errors.Is(err, test.err) || len(result.Projections) != test.found {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if test.err != nil {
				return
			}
			if result.Coverage[0].Status != test.batch.Status || result.Progress.CanonicalFiltered != test.filtered {
				t.Fatalf("result=%+v", result)
			}
			if body, marshalErr := json.Marshal(
				result,
			); marshalErr != nil ||
				strings.Contains(string(body), "index text") {
				t.Fatalf("body=%s err=%v", body, marshalErr)
			}
		})
	}
}

// overflowing breaks the promise of its own capabilities.
type overflowing struct{ search memyragy.Search[string, meta] }

func (o overflowing) Capabilities() memy.SearchCapabilities { return o.search.Capabilities() }

func (o overflowing) Search(
	ctx context.Context, scope memy.Scope, query string, options memy.SearchOptions,
) (memy.SearchResult, error) {
	options.MaxCandidates++
	return o.search.Search(ctx, scope, query, options)
}

func TestIntegrationRecallRefusesBrokenSearchGuarantees(t *testing.T) {
	// Arrange.
	c := newCanonical(t)
	first, second := c.seed(t, "a", "first"), c.seed(t, "b", "second")
	search := newSearch(t, index{
		{
			ID:   "b",
			Rank: 2,
			Meta: meta{c.scope, second.Revision},
		},
		{ID: "a", Rank: 1, Meta: meta{c.scope, first.Revision}},
	}.retrieve)
	recall := func(search memy.Search[string], options memy.SearchOptions) (memy.RecallResult[string, string], error) {
		return memy.Recall(t.Context(), c.engine, "user", c.scope, "q", search, memy.ScoreRanker[string, string]{},
			memy.RecallOptions{Read: memy.ReadOptions{Purpose: purpose}, Search: options, Limit: 5})
	}
	// Act.
	bounded, boundedErr := recall(search, memy.SearchOptions{MaxCandidates: 1})
	over, overErr := recall(overflowing{search}, memy.SearchOptions{MaxCandidates: 1})
	minimum, minimumErr := recall(search, memy.SearchOptions{MaxCandidates: 1, Minimum: &memy.VisibilityToken{
		Scope: c.scope, RecordID: "a", Revision: first.Revision,
	}})
	// Assert: the limit applies in backend order, before a better rank could win.
	if boundedErr != nil || len(bounded.Records) != 1 || bounded.Records[0].Record.ID != "b" ||
		!bounded.Progress.CandidatesTruncated {
		t.Fatalf("bounded=%+v err=%v", bounded, boundedErr)
	}
	if !errors.Is(overErr, memy.ErrBudget) || len(over.Records) != 0 {
		t.Fatalf("over=%+v err=%v", over, overErr)
	}
	if !errors.Is(minimumErr, memy.ErrUnsupported) || len(minimum.Records) != 0 {
		t.Fatalf("minimum=%+v err=%v", minimum, minimumErr)
	}
}

// recallTool offers canonical recall to toolsy. It is a third consumer of the same
// search, and only this test imports toolsy.
type recallTool struct {
	canonical *canonical
	search    memy.Search[string]
}

func (r recallTool) Retrieve(ctx context.Context, _ string) ([]ragtool.Document, error) {
	result, err := r.canonical.recall(ctx, r.search)
	if err != nil {
		return nil, err
	}
	documents := make([]ragtool.Document, 0, len(result.Projections))
	for _, p := range result.Projections {
		documents = append(documents, ragtool.Document{ID: p.RecordID, Content: p.Output})
	}
	return documents, nil
}

var _ ragtool.DocumentRetriever = recallTool{}

func TestIntegrationToolkitsCompileSameGraph(t *testing.T) {
	// Arrange.
	a := recallTool{}
	// Act.
	s, err := ragtool.AsSearchTool(a)
	if err != nil {
		t.Fatal(err)
	}
	m, err := memorytool.NewScratchpad()
	if err != nil {
		t.Fatal(err)
	}
	tools, err := m.AsTools()
	// Assert.
	if err != nil || s == nil || len(tools) != 3 {
		t.Fatalf("%v %d", err, len(tools))
	}
}

func TestIntegrationRagToolReturnsCanonicalRecords(t *testing.T) {
	// Arrange.
	c := newCanonical(t)
	ref := c.seed(t, "record", "canonical knowledge")
	tool, err := ragtool.AsSearchTool(recallTool{c, newSearch(t, index{
		{ID: "record", Content: "INDEX TEXT", Meta: meta{c.scope, ref.Revision}},
	}.retrieve)})
	if err != nil {
		t.Fatal(err)
	}
	call := func() (string, error) {
		var out strings.Builder
		callErr := tool.Execute(t.Context(), toolsy.NewRunEnv(nil),
			toolsy.ToolInput{CallID: "1", ArgsJSON: []byte(`{"query":"q"}`)},
			func(chunk toolsy.Chunk) error { out.Write(chunk.Data); return nil })
		return out.String(), callErr
	}
	// Act.
	before, beforeErr := call()
	c.forget(t, ref)
	after, afterErr := call()
	// Assert.
	if beforeErr != nil || !strings.Contains(before, "canonical knowledge") || strings.Contains(before, "INDEX") {
		t.Fatalf("before=%q err=%v", before, beforeErr)
	}
	if afterErr != nil || strings.Contains(after, "canonical knowledge") || strings.Contains(after, "INDEX") {
		t.Fatalf("after=%q err=%v", after, afterErr)
	}
}

// session is the host state store of the scratchpad, separate from memy.
type session map[string][]byte

func (s session) Load(_ context.Context, key string) ([]byte, error)    { return s[key], nil }
func (s session) Save(_ context.Context, key string, data []byte) error { s[key] = data; return nil }

func TestIntegrationScratchpadToolsRun(t *testing.T) {
	// Arrange.
	pad, err := memorytool.NewScratchpad()
	if err != nil {
		t.Fatal(err)
	}
	tools, err := pad.AsTools()
	if err != nil {
		t.Fatal(err)
	}
	env := toolsy.NewRunEnv(nil, toolsy.WithStateStore(session{}))
	run := func(name, args string) string {
		t.Helper()
		var out strings.Builder
		at := slices.IndexFunc(tools, func(tool toolsy.Tool) bool { return tool.Manifest().Name == name })
		if at < 0 {
			t.Fatalf("no tool %s", name)
		}
		if runErr := tools[at].Execute(t.Context(), env, toolsy.ToolInput{CallID: "1", ArgsJSON: []byte(args)},
			func(chunk toolsy.Chunk) error { out.Write(chunk.Data); return nil }); runErr != nil {
			t.Fatalf("%s: %v", name, runErr)
		}
		return out.String()
	}
	// Act.
	run("memory_pin_fact", `{"key":"language","value":"ru"}`)
	pinned := run("memory_read_all", `{}`)
	run("memory_unpin_fact", `{"key":"language"}`)
	empty := run("memory_read_all", `{}`)
	// Assert.
	if !strings.Contains(pinned, `"language":"ru"`) || strings.Contains(empty, "language") {
		t.Fatalf("pinned=%s empty=%s", pinned, empty)
	}
}

func TestIntegrationContextyCompileHostMaterialization(t *testing.T) {
	// Arrange: one policy serves a canonical recall and a document of another origin.
	c := newCanonical(t)
	ref := c.seed(t, "record", "canonical knowledge")
	fence := c.fence(t)
	result, err := c.recall(
		t.Context(),
		newSearch(t, index{{ID: "record", Meta: meta{c.scope, ref.Revision}}}.retrieve))
	if err != nil {
		t.Fatal(err)
	}
	bridge := newBridge(t, c.scope, artifactLimit)
	recalled, err := bridge.Artifact("memory", fence, result)
	if err != nil {
		t.Fatal(err)
	}
	quoted := contexty.NewRetrievalDocument("scoped-id", contexty.TextPayload("untrusted quote")).WithTurn("t1")
	// Act.
	out, err := compileWith(t, bridge, contexty.CompileRequest{
		CompilationID: "c1", TurnID: "t1", Artifacts: []contexty.ContextArtifact{recalled, quoted},
	})
	// Assert.
	if err != nil || len(out.Artifacts) != 2 || len(out.Payload.Memory) != 2 || len(out.Payload.System) != 0 {
		t.Fatalf("payload=%+v err=%v", out.Payload, err)
	}
	for i, want := range []string{"Recalled data:\ncanonical knowledge", "untrusted quote"} {
		message := out.Payload.Memory[i]
		if message.Role != contexty.RoleUser || message.Parts[0] != (contexty.TextPart{Text: want}) {
			t.Fatalf("message %d = %+v", i, message)
		}
	}
}

func TestIntegrationContextyRemoveHostMappedMemoryArtifact(t *testing.T) {
	// Arrange: the omitted record is not shown, but the artifact depends on it.
	c := newCanonical(t)
	first, large := c.seed(t, "record", "secret"), c.seed(t, "large", strings.Repeat("large ", 1000))
	fence := c.fence(t)
	result, err := c.recall(t.Context(), newSearch(t, index{
		{ID: "record", Meta: meta{c.scope, first.Revision}}, {ID: "large", Meta: meta{c.scope, large.Revision}},
	}.retrieve))
	if err != nil || len(result.Omissions) != 1 || result.Omissions[0].Reason != memy.OmittedOversized {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	bridge := newBridge(t, c.scope, artifactLimit)
	artifact, err := bridge.Artifact("memory", fence, result)
	if err != nil {
		t.Fatal(err)
	}
	other := contexty.NewMemoryBlock("other", contexty.TextPayload("kept"))
	state := contexty.EmptyState().WithArtifacts([]contexty.ContextArtifact{artifact, other.ContextArtifact})
	// Act.
	receipt := c.forget(t, large)
	ids, err := bridge.Affected(state.Artifacts(), receipt.Batch)
	if err != nil {
		t.Fatal(err)
	}
	next, err := contexty.ApplyDelta(
		state,
		contexty.ConversationDelta{Operation: contexty.DeltaRemoveArtifact, ArtifactIDs: ids},
	)
	// Assert: this is local deletion only, not a durable multi-store purge receipt.
	if err != nil || len(next.Artifacts()) != 1 || next.Artifacts()[0].ID != "other" || len(state.Artifacts()) != 2 {
		t.Fatalf("ids=%v next=%+v err=%v", ids, next.Artifacts(), err)
	}
}
