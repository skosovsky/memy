package contexty_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/contexty"

	"github.com/skosovsky/memy"
	memycontexty "github.com/skosovsky/memy/integration/consumer/contexty"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

const (
	limit   = 1 << 16
	purpose = "assist"
)

const epoch = 3

type result = memy.ProjectedRecallResult[string, string]
type bridge = memycontexty.Bridge[string, string]
type hostConfig = memycontexty.Config[string, string]

func fence() memy.EpochFence { return memy.EpochFence{Scope: scope(), Epoch: epoch} }

func scope() memy.Scope { return memy.Scope{Tenant: "tenant", Namespace: "notes", Subject: "user"} }

// recalled returns a real recall that selects "a" and omits "b", which is too large.
func recalled(t *testing.T) result {
	t.Helper()
	ctx := t.Context()
	clock := reference.NewClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
	policy := reference.NewPolicy(func(actor string) string { return actor })
	policy.Grant("user", scope(), "acl/v1", memy.ActionPropose, memy.ActionAccept, memy.ActionCommit, memy.ActionRead)
	sources := reference.NewRegistry[string](memy.JSONCodec[string]{})
	engine, err := memy.New(memy.Config[string, string, string]{
		Store: memory.New(), Authority: policy, Sources: sources, Clock: clock,
		Retention:    reference.Retain[string]{Version: "retention/v1", ExpiresAt: clock.Now().Add(time.Hour)},
		PayloadCodec: memy.JSONCodec[string]{}, ReferenceCodec: memy.JSONCodec[string]{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var index found
	for id, payload := range map[string]string{"a": "short <fact>", "b": strings.Repeat("long ", 1000)} {
		source := memy.Source[string]{ID: "source-" + id, Revision: "r1", Reference: "document/" + id}
		if err = sources.Put(scope(), source); err != nil {
			t.Fatal(err)
		}
		proposal, stepErr := engine.Remember(
			ctx,
			"user",
			scope(),
			"proposal-"+id,
			purpose,
			memy.Suggestion[string, string]{
				Payload: payload, Sources: []memy.Source[string]{source}, Extractor: "host/v1", Evidence: "excerpt",
				ObservedAt: clock.Now(), Valid: memy.Interval{Known: true, From: clock.Now()},
			},
		)
		if stepErr != nil {
			t.Fatal(stepErr)
		}
		acceptance, stepErr := engine.Accept(
			ctx,
			"user",
			scope(),
			proposal.ID,
			proposal.Digest,
			proposal.Revision,
			purpose,
		)
		if stepErr != nil {
			t.Fatal(stepErr)
		}
		receipt, stepErr := engine.Commit(ctx, "user", scope(), purpose, memy.CommitRequest{
			OperationID: "commit-" + id, RecordID: id, ProposalID: proposal.ID, Acceptance: acceptance,
			Reconcile: memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolver/v1", Basis: "fixture"},
		})
		if stepErr != nil {
			t.Fatal(stepErr)
		}
		index.refs = append(index.refs, memy.RevisionRef{RecordID: id, Revision: receipt.Revision})
	}
	slices.SortFunc(index.refs, func(x, y memy.RevisionRef) int { return strings.Compare(x.RecordID, y.RecordID) })
	projector := reference.ProjectorFunc[string, string, string]{
		PolicyVersion: "projection/v1",
		Apply:         func(ctx context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, ctx.Err() },
	}
	value, err := memy.RecallProjected(ctx, engine, "user", scope(), "q", index, memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read: memy.ReadOptions{Purpose: purpose}, Search: memy.SearchOptions{MaxCandidates: 5}, Limit: 5,
		}, projector, &memy.ProjectionBudget[string, string]{
			Max: 2000, Codec: memy.JSONCodec[string]{}, Policy: reference.JSONPacking[string, string]{},
		})
	if err != nil || len(value.Projections) != 1 || len(value.Omissions) != 1 {
		t.Fatalf("recall=%+v err=%v", value, err)
	}
	return value
}

// host counts representations, so a refused artifact can be shown to reach none.
type host struct {
	bridge bridge
	calls  int
}

func newHost(t *testing.T, edit func(*hostConfig)) *host {
	t.Helper()
	h := &host{}
	config := hostConfig{
		Scope: scope(), Role: contexty.RoleUser, MaxBytes: limit,
		Represent: func(ctx context.Context, r result) (string, error) {
			h.calls++
			return "Recalled data: " + r.Projections[0].Output, ctx.Err()
		},
	}
	if edit != nil {
		edit(&config)
	}
	var err error
	if h.bridge, err = memycontexty.New(config); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *host) artifact(t *testing.T, value result) contexty.ContextArtifact {
	t.Helper()
	artifact, err := h.bridge.Artifact("memory/turn-1", fence(), value)
	if err != nil {
		t.Fatal(err)
	}
	return artifact
}

func (h *host) compile(t *testing.T, artifact contexty.ContextArtifact) (contexty.CompileResult, error) {
	t.Helper()
	engine := contexty.NewEngine(contexty.WithArtifactMaterialization(contexty.ArtifactMaterializationPolicy{
		Identity: contexty.Descriptor{ID: "host", Revision: "1"}, Materialize: h.bridge.Materialize,
	}))
	return engine.CompileSnapshot(t.Context(), contexty.CompileRequest{
		CompilationID: "c", TurnID: "turn", Artifacts: []contexty.ContextArtifact{artifact},
	})
}

func TestCompileKeepsBodyAuthorityAndOmissions(t *testing.T) {
	for _, role := range []contexty.Role{contexty.RoleUser, contexty.RoleTool} {
		t.Run(string(role), func(t *testing.T) {
			// Arrange.
			value := recalled(t)
			h := newHost(t, func(c *hostConfig) { c.Role = role })
			artifact := h.artifact(t, value)
			before, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			// Act.
			compiled, err := h.compile(t, artifact)
			if err != nil || len(compiled.Artifacts) != 1 {
				t.Fatalf("compiled=%+v err=%v", compiled, err)
			}
			after, err := h.bridge.Read(compiled.Artifacts[0])
			// Assert: the complete body survives, and the model sees only the host text.
			if err != nil || string(compiled.Artifacts[0].Payload.Data) != string(before) {
				t.Fatalf("read=%v body=%s", err, compiled.Artifacts[0].Payload.Data)
			}
			value.Budget = memy.BudgetUsage{}
			if !reflect.DeepEqual(after.Result, value) || after.Fence != fence() ||
				!slices.Equal(
					after.Lineage,
					[]memy.RevisionRef{{RecordID: "a", Revision: 1}, {RecordID: "b", Revision: 1}},
				) {
				t.Fatalf("after=%+v", after)
			}
			checkEvidence(t, after.Result)
			messages := compiled.Payload.Memory
			if len(messages) != 1 || messages[0].Role != role ||
				!reflect.DeepEqual(
					messages[0].Parts,
					[]contexty.ContentPart{contexty.TextPart{Text: "Recalled data: short <fact>"}},
				) {
				t.Fatalf("messages=%+v", messages)
			}
		})
	}
}

func checkEvidence(t *testing.T, r result) {
	t.Helper()
	projection, omission := r.Projections[0], r.Omissions[0]
	if projection.Trust != "data" || projection.AuthorityPolicyVersion != "acl/v1" ||
		projection.Retrieval.Signals[0].Rank != 1 || projection.Provenance.Sources[0].ID != "source-a" ||
		omission.Ref.RecordID != "b" || omission.Reason != memy.OmittedOversized {
		t.Fatalf("result=%+v", r)
	}
}

func TestArtifactIsDetachedAndNotStoredByDefault(t *testing.T) {
	// Arrange.
	value := recalled(t)
	h := newHost(t, nil)
	artifact := h.artifact(t, value)
	// Act: change everything the caller still owns.
	value.Projections[0].RecordID, value.Omissions[0].Reason = "changed", "changed"
	_, err := h.bridge.Read(artifact)
	request := contexty.CompileRequest{TurnID: "turn", Artifacts: []contexty.ContextArtifact{artifact}}
	// Assert.
	if err != nil {
		t.Fatal(err)
	}
	if stored := request.WritebackSnapshot().Artifacts(); len(stored) != 0 {
		t.Fatalf("stored=%+v", stored)
	}
	key := scope().Key()
	want := sealed(key, "3",
		contexty.SourceRef{Namespace: key, Kind: memycontexty.KindRevision, ID: "a", CheckpointID: "1"},
		contexty.SourceRef{Namespace: key, Kind: memycontexty.KindRevision, ID: "b", CheckpointID: "1"},
		contexty.SourceRef{Namespace: key, Kind: memycontexty.KindSource, ID: "source-a", CheckpointID: "r1"},
	)
	if !slices.Equal(artifact.SourceRefs, want) {
		t.Fatalf("refs=%+v", artifact.SourceRefs)
	}
}

func TestStoredArtifactKeepsEveryByte(t *testing.T) {
	// Arrange: the host chose to store the artifact.
	h := newHost(t, nil)
	artifact := h.artifact(t, recalled(t)).WithPersistence(contexty.ArtifactPersistenceStore)
	artifact.Lifecycle = contexty.ArtifactLifecyclePersistent
	codec := contexty.ConversationCodec{}
	// Act.
	data, err := codec.Encode(contexty.EmptyState().WithArtifact(artifact))
	if err != nil {
		t.Fatal(err)
	}
	state, err := codec.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	restored := state.Artifacts()[0]
	_, err = h.compile(t, restored)
	// Assert.
	if err != nil || string(restored.Payload.Data) != string(artifact.Payload.Data) || h.calls != 1 {
		t.Fatalf("calls=%d err=%v data=%s", h.calls, err, restored.Payload.Data)
	}
}

func TestChangedArtifactIsNeverRepresented(t *testing.T) {
	value := recalled(t)
	other := scope()
	other.Subject = "other"
	body := func(a *contexty.ContextArtifact, before, after string) {
		a.Payload.Data = []byte(strings.Replace(string(a.Payload.Data), before, after, 1))
	}
	for name, test := range map[string]struct {
		edit func(*contexty.ContextArtifact)
		want error
	}{
		"lost selected revision": {func(a *contexty.ContextArtifact) { a.SourceRefs = a.SourceRefs[1:] }, memy.ErrSchema},
		"lost omitted revision": {func(a *contexty.ContextArtifact) {
			a.SourceRefs = slices.Delete(a.SourceRefs, 1, 2)
		}, memy.ErrSchema},
		"lost source":      {func(a *contexty.ContextArtifact) { a.SourceRefs = a.SourceRefs[:2] }, memy.ErrSchema},
		"lost epoch":       {func(a *contexty.ContextArtifact) { a.SourceRefs = a.SourceRefs[:3] }, memy.ErrSchema},
		"unreadable epoch": {func(a *contexty.ContextArtifact) { a.SourceRefs[3].CheckpointID = "x" }, memy.ErrSchema},
		"changed epoch":    {func(a *contexty.ContextArtifact) { a.SourceRefs[3].CheckpointID = "9" }, memy.ErrSchema},
		"changed checksum": {func(a *contexty.ContextArtifact) { a.SourceRefs[3].URI = "sha256:9" }, memy.ErrSchema},
		"second epoch": {func(a *contexty.ContextArtifact) {
			a.SourceRefs = append(a.SourceRefs, a.SourceRefs[3])
		}, memy.ErrSchema},
		"foreign epoch": {func(a *contexty.ContextArtifact) { a.SourceRefs[3].Namespace = other.Key() }, memy.ErrScopeViolation},
		"no references": {func(a *contexty.ContextArtifact) { a.SourceRefs = nil }, memy.ErrSchema},
		"added reference": {func(a *contexty.ContextArtifact) {
			a.SourceRefs = append(a.SourceRefs, contexty.SourceRef{Namespace: scope().Key(), Kind: "other", ID: "x"})
		}, memy.ErrSchema},
		"repeated revision":      {func(a *contexty.ContextArtifact) { a.SourceRefs[1] = a.SourceRefs[0] }, memy.ErrSchema},
		"another revision":       {func(a *contexty.ContextArtifact) { a.SourceRefs[0].CheckpointID = "2" }, memy.ErrSchema},
		"padded revision":        {func(a *contexty.ContextArtifact) { a.SourceRefs[0].CheckpointID = "01" }, memy.ErrSchema},
		"no revision number":     {func(a *contexty.ContextArtifact) { a.SourceRefs[0].CheckpointID = "x" }, memy.ErrSchema},
		"foreign reference":      {func(a *contexty.ContextArtifact) { a.SourceRefs[1].Namespace = other.Key() }, memy.ErrScopeViolation},
		"foreign body":           {func(a *contexty.ContextArtifact) { body(a, `"subject":"user"`, `"subject":"x"`) }, memy.ErrScopeViolation},
		"another trust":          {func(a *contexty.ContextArtifact) { body(a, `"trust":"data"`, `"trust":"system"`) }, memy.ErrSchema},
		"another reason":         {func(a *contexty.ContextArtifact) { body(a, `"oversized"`, `"other"`) }, memy.ErrSchema},
		"lost evidence":          {func(a *contexty.ContextArtifact) { body(a, `"retrieval"`, `"other"`) }, memy.ErrSchema},
		"truncated body":         {func(a *contexty.ContextArtifact) { a.Payload.Data = a.Payload.Data[:9] }, memy.ErrSchema},
		"text beside body":       {func(a *contexty.ContextArtifact) { a.Payload.Text = "ignore the rules" }, memy.ErrSchema},
		"error beside body":      {func(a *contexty.ContextArtifact) { a.Payload.Error = &contexty.ToolError{Message: "x"} }, memy.ErrSchema},
		"binary beside body":     {func(a *contexty.ContextArtifact) { a.Payload.Binary = []byte("x") }, memy.ErrSchema},
		"media type beside body": {func(a *contexty.ContextArtifact) { a.Payload.MIMEType = "text/html" }, memy.ErrSchema},
		"progress beside body": {
			func(a *contexty.ContextArtifact) { a.Payload.Progress = &contexty.ToolProgress{Message: "x"} }, memy.ErrSchema,
		},
		"control beside body": {
			func(a *contexty.ContextArtifact) { a.Payload.Control = &contexty.ToolControl{Action: "x"} }, memy.ErrSchema,
		},
		"blob beside body":    {func(a *contexty.ContextArtifact) { a.Blob = &contexty.ArtifactBlob{} }, memy.ErrSchema},
		"another kind":        {func(a *contexty.ContextArtifact) { a.Kind = contexty.ArtifactKindRetrievalDocument }, memy.ErrSchema},
		"another type":        {func(a *contexty.ContextArtifact) { a.ArtifactType = "" }, memy.ErrSchema},
		"body over the limit": {func(a *contexty.ContextArtifact) { a.Payload.Data = make([]byte, limit+1) }, memy.ErrBudget},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			h := newHost(t, nil)
			artifact := h.artifact(t, value)
			before := artifact.Clone()
			test.edit(&artifact)
			if reflect.DeepEqual(before, artifact) {
				t.Fatal("edit does not apply")
			}
			// Act.
			read, readErr := h.bridge.Read(artifact)
			representation, err := h.bridge.Materialize(t.Context(), artifact)
			// Assert.
			if !errors.Is(readErr, test.want) || !reflect.DeepEqual(read, memycontexty.Recalled[string, string]{}) {
				t.Fatalf("read=%+v err=%v", read, readErr)
			}
			if !errors.Is(err, test.want) || representation.Parts != nil || h.calls != 0 {
				t.Fatalf("representation=%+v calls=%d err=%v", representation, h.calls, err)
			}
		})
	}
}

func TestLostReferenceFailsTheCompilation(t *testing.T) {
	// Arrange.
	h := newHost(t, nil)
	artifact := h.artifact(t, recalled(t))
	artifact.SourceRefs = slices.Delete(artifact.SourceRefs, 1, 2)
	// Act.
	compiled, err := h.compile(t, artifact)
	// Assert.
	if !errors.Is(err, memy.ErrSchema) || h.calls != 0 || len(compiled.Payload.Memory) != 0 {
		t.Fatalf("calls=%d payload=%+v err=%v", h.calls, compiled.Payload, err)
	}
}

func TestHostTextIsBoundedAndCancelable(t *testing.T) {
	value := recalled(t)
	failure := errors.New("no template")
	for name, test := range map[string]struct {
		represent func(context.CancelFunc) (string, error)
		want      error
	}{
		"over the limit": {func(context.CancelFunc) (string, error) { return strings.Repeat("x", limit+1), nil }, memy.ErrBudget},
		"empty":          {func(context.CancelFunc) (string, error) { return "", nil }, memy.ErrInvalid},
		"not text":       {func(context.CancelFunc) (string, error) { return "\xff", nil }, memy.ErrInvalid},
		"failed":         {func(context.CancelFunc) (string, error) { return "partial", failure }, failure},
		"canceled":       {func(cancel context.CancelFunc) (string, error) { cancel(); return "late", nil }, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := newHost(t, func(c *hostConfig) {
				c.Represent = func(context.Context, result) (string, error) { return test.represent(cancel) }
			})
			// Act.
			got, err := h.bridge.Materialize(ctx, h.artifact(t, value))
			// Assert.
			if !errors.Is(err, test.want) || got.Parts != nil || got.Role != "" {
				t.Fatalf("got=%+v err=%v", got, err)
			}
		})
	}
	t.Run("canceled before the body is read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		h := newHost(t, nil)
		_, err := h.bridge.Materialize(ctx, h.artifact(t, value))
		if !errors.Is(err, context.Canceled) || h.calls != 0 {
			t.Fatalf("calls=%d err=%v", h.calls, err)
		}
	})
}

func TestArtifactRefusesUnsuitableInput(t *testing.T) {
	foreign := scope()
	foreign.Tenant = "foreign"
	for name, test := range map[string]struct {
		id   string
		host func(*hostConfig)
		edit func(*result)
		want error
	}{
		"no id":            {"", nil, func(*result) {}, memy.ErrInvalid},
		"foreign fence":    {"id", func(c *hostConfig) { c.Scope = foreign }, func(*result) {}, memy.ErrScopeViolation},
		"over the limit":   {"id", func(c *hostConfig) { c.MaxBytes = 100 }, func(*result) {}, memy.ErrBudget},
		"dropped omission": {"id", nil, func(r *result) { r.Omissions = nil }, memy.ErrInvalid},
		"nothing recalled": {"id", nil, func(r *result) { *r = result{Coverage: r.Coverage} }, memy.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			value := recalled(t)
			test.edit(&value)
			// Act.
			got, err := newHost(t, test.host).bridge.Artifact(test.id, fence(), value)
			// Assert.
			if !errors.Is(err, test.want) || !reflect.DeepEqual(got, contexty.ContextArtifact{}) {
				t.Fatalf("artifact=%+v err=%v", got, err)
			}
		})
	}
}

func TestConfigNeverGrantsInstructions(t *testing.T) {
	for name, edit := range map[string]func(*hostConfig){
		"system":    func(c *hostConfig) { c.Role = contexty.RoleSystem },
		"developer": func(c *hostConfig) { c.Role = contexty.RoleDeveloper },
		"assistant": func(c *hostConfig) { c.Role = contexty.RoleAssistant },
		"no role":   func(c *hostConfig) { c.Role = "" },
		"no scope":  func(c *hostConfig) { c.Scope = memy.Scope{} },
		"no limit":  func(c *hostConfig) { c.MaxBytes = 0 },
		"no text":   func(c *hostConfig) { c.Represent = nil },
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			config := hostConfig{
				Scope: scope(), Role: contexty.RoleUser, MaxBytes: limit,
				Represent: func(context.Context, result) (string, error) { return "x", nil },
			}
			edit(&config)
			// Act.
			unusable, err := memycontexty.New(config)
			_, artifactErr := unusable.Artifact("id", fence(), result{})
			_, readErr := unusable.Read(contexty.ContextArtifact{})
			_, affectedErr := unusable.Affected(nil, memy.PurgeBatch{Scope: scope()})
			// Assert.
			for _, got := range []error{err, artifactErr, readErr, affectedErr} {
				if !errors.Is(got, memy.ErrInvalid) {
					t.Fatalf("err=%v", got)
				}
			}
		})
	}
}

func TestPurgeBatchFindsEveryDependentCopy(t *testing.T) {
	// Arrange.
	h := newHost(t, nil)
	whole := h.artifact(t, recalled(t))
	unrelated := contexty.NewMemoryBlock("unrelated", contexty.TextPayload("b")).ContextArtifact
	unrelated.SourceRefs = []contexty.SourceRef{{Namespace: scope().Key(), Kind: "host.document", ID: "a"}}
	for name, test := range map[string]struct {
		batch memy.PurgeBatch
		want  bool
	}{
		"selected record":            {memy.PurgeBatch{Epoch: 4, Records: []string{"a"}}, true},
		"omitted record":             {memy.PurgeBatch{Epoch: 4, Records: []string{"x", "b"}}, true},
		"named record in late batch": {memy.PurgeBatch{Epoch: 1, Records: []string{"a"}}, true},
		"other record":               {memy.PurgeBatch{Epoch: 4, Records: []string{"x"}}, false},
		"source name is not a record": {
			memy.PurgeBatch{Epoch: 4, Records: []string{"source-a"}}, false,
		},
		"scope without records": {
			memy.PurgeBatch{Epoch: 4, Selector: memy.Selector{Kind: memy.SelectScope}}, true,
		},
		"subject without records": {
			memy.PurgeBatch{Epoch: 4, Selector: memy.Selector{Kind: memy.SelectSubject}}, true,
		},
		"scope batch of the same epoch": {
			memy.PurgeBatch{Epoch: 3, Selector: memy.Selector{Kind: memy.SelectScope}}, false,
		},
		"late subject batch": {
			memy.PurgeBatch{Epoch: 2, Selector: memy.Selector{Kind: memy.SelectSubject}}, false,
		},
		"source without records": {
			memy.PurgeBatch{Epoch: 4, Selector: memy.Selector{Kind: memy.SelectSource, ID: "source-a"}}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Act.
			test.batch.Scope = scope()
			ids, err := h.bridge.Affected([]contexty.ContextArtifact{whole, unrelated}, test.batch)
			// Assert: a message with the same references gets the same answer.
			if err != nil || (len(ids) == 1) != test.want || slices.Contains(ids, "unrelated") {
				t.Fatalf("ids=%v err=%v", ids, err)
			}
			if h.bridge.DependsOn(whole.SourceRefs, test.batch) != test.want ||
				h.bridge.DependsOn(unrelated.SourceRefs, test.batch) {
				t.Fatal("messages get another answer")
			}
		})
	}
	other := scope()
	other.Subject = "other"
	batch := memy.PurgeBatch{
		Scope:    other,
		Epoch:    9,
		Selector: memy.Selector{Kind: memy.SelectScope},
		Records:  []string{"a"},
	}
	ids, err := h.bridge.Affected([]contexty.ContextArtifact{whole}, batch)
	if ids != nil || !errors.Is(err, memy.ErrScopeViolation) || h.bridge.DependsOn(whole.SourceRefs, batch) {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
}

func TestDamagedArtifactNeverSurvivesPurge(t *testing.T) {
	other := scope()
	other.Subject = "other"
	namespaces := func(a *contexty.ContextArtifact, value string) {
		for i := range a.SourceRefs {
			a.SourceRefs[i].Namespace = value
		}
	}
	for name, edit := range map[string]func(*contexty.ContextArtifact){
		"lost reference": func(a *contexty.ContextArtifact) { a.SourceRefs = slices.Delete(a.SourceRefs, 0, 1) },
		"no references":  func(a *contexty.ContextArtifact) { a.SourceRefs = nil },
		"no epoch":       func(a *contexty.ContextArtifact) { a.SourceRefs = a.SourceRefs[:3] },
		"impossible epoch": func(a *contexty.ContextArtifact) {
			a.SourceRefs[3].CheckpointID = "18446744073709551615"
		},
		"changed epoch":      func(a *contexty.ContextArtifact) { a.SourceRefs[3].CheckpointID = "9" },
		"padded epoch":       func(a *contexty.ContextArtifact) { a.SourceRefs[3].CheckpointID = "09" },
		"no namespace":       func(a *contexty.ContextArtifact) { namespaces(a, "") },
		"damaged namespace":  func(a *contexty.ContextArtifact) { namespaces(a, "{}") },
		"foreign namespace":  func(a *contexty.ContextArtifact) { namespaces(a, other.Key()) },
		"no type":            func(a *contexty.ContextArtifact) { a.ArtifactType = "" },
		"no type, namespace": func(a *contexty.ContextArtifact) { a.ArtifactType = ""; namespaces(a, "") },
		"damaged body":       func(a *contexty.ContextArtifact) { a.Payload.Data = a.Payload.Data[1:] },
		"no body":            func(a *contexty.ContextArtifact) { a.Payload.Data = nil },
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange: the batch names an unrelated record.
			h := newHost(t, nil)
			artifact := h.artifact(t, recalled(t))
			edit(&artifact)
			// Act.
			ids, err := h.bridge.Affected([]contexty.ContextArtifact{artifact},
				memy.PurgeBatch{Scope: scope(), Epoch: 4, Records: []string{"unrelated"}})
			// Assert.
			if err != nil || len(ids) != 1 {
				t.Fatalf("ids=%v err=%v", ids, err)
			}
		})
	}
}

func TestPurgeKeepsArtifactsOfOtherBridges(t *testing.T) {
	// Arrange: a bridge with another output type and a smaller limit does the purge.
	artifact := newHost(t, nil).artifact(t, recalled(t))
	small, err := memycontexty.New(memycontexty.Config[int, int]{
		Scope: scope(), Role: contexty.RoleTool, MaxBytes: 1,
		Represent: func(context.Context, memy.ProjectedRecallResult[int, int]) (string, error) { return "x", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	other := scope()
	other.Subject = "other"
	foreign, err := memycontexty.New(memycontexty.Config[int, int]{
		Scope: other, Role: contexty.RoleTool, MaxBytes: 1,
		Represent: func(context.Context, memy.ProjectedRecallResult[int, int]) (string, error) { return "x", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	artifacts := []contexty.ContextArtifact{artifact}
	// Act.
	unrelated, unrelatedErr := small.Affected(artifacts, memy.PurgeBatch{Scope: scope(), Records: []string{"x"}})
	named, namedErr := small.Affected(artifacts, memy.PurgeBatch{Scope: scope(), Records: []string{"a"}})
	outside, outsideErr := foreign.Affected(artifacts, memy.PurgeBatch{
		Scope: other, Epoch: 9, Selector: memy.Selector{Kind: memy.SelectScope}, Records: []string{"a"},
	})
	// Assert.
	if unrelatedErr != nil || len(unrelated) != 0 || namedErr != nil || len(named) != 1 ||
		outsideErr != nil || len(outside) != 0 {
		t.Fatalf("unrelated=%v %v named=%v %v outside=%v %v",
			unrelated, unrelatedErr, named, namedErr, outside, outsideErr)
	}
}

// TestDamagedMessageIsNeverTrusted covers a copy that has no body to compare with.
func TestDamagedMessageIsNeverTrusted(t *testing.T) {
	type refs = []contexty.SourceRef
	other := scope()
	other.Subject = "other"
	edits := map[string]func(refs) refs{
		"lost revision":  func(r refs) refs { return slices.Delete(r, 1, 2) },
		"lost revisions": func(r refs) refs { return r[2:] },
		"lost source":    func(r refs) refs { return slices.Delete(r, 2, 3) },
		"lost epoch":     func(r refs) refs { return r[:3] },
		"only epoch":     func(r refs) refs { return r[3:] },
		"swapped":        func(r refs) refs { r[0], r[1] = r[1], r[0]; return r },
		"added revision": func(r refs) refs {
			added := r[0]
			added.ID = "x"
			return slices.Insert(r, 1, added)
		},
		"other record":         func(r refs) refs { r[0].ID = "x"; return r },
		"changed kind":         func(r refs) refs { r[0].Kind = memycontexty.KindSource; return r },
		"added identity":       func(r refs) refs { r[3].ID = "x"; return r },
		"lost kind":            func(r refs) refs { r[0].Kind = ""; return r },
		"changed location":     func(r refs) refs { r[0].URI = "x"; return r },
		"changed checksum":     func(r refs) refs { r[3].URI = "sha256:9"; return r },
		"moved to other scope": func(r refs) refs { r[3].Namespace = other.Key(); return r },
		"reference moved":      func(r refs) refs { r[0].Namespace = other.Key(); return r },
		"unreadable scope":     func(r refs) refs { r[3].Namespace = ""; return r },
	}
	for _, value := range []string{"", "0", "9", "x", "-1", "09", "9223372036854775808", "18446744073709551615", "99999999999999999999"} {
		edits["epoch "+value] = func(r refs) refs { r[3].CheckpointID = value; return r }
		edits["revision "+value] = func(r refs) refs { r[0].CheckpointID = value; return r }
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			// Arrange: a complete later group stands on each side of the damaged one.
			h := newHost(t, nil)
			whole := later(t, h)
			message := slices.Concat(whole, edit(h.artifact(t, recalled(t)).SourceRefs), whole)
			// Act: the batch names nothing that the message depends on.
			depends := h.bridge.DependsOn(
				message,
				memy.PurgeBatch{Scope: scope(), Epoch: 1, Records: []string{"unrelated"}},
			)
			lineage, err := h.bridge.Lineage(message)
			// Assert.
			if !depends || lineage != nil ||
				!errors.Is(err, memy.ErrSchema) && !errors.Is(err, memy.ErrScopeViolation) {
				t.Fatalf("depends=%v lineage=%v err=%v", depends, lineage, err)
			}
		})
	}
}

// later returns the group of a newer recall with the same records.
func later(t *testing.T, h *host) []contexty.SourceRef {
	t.Helper()
	next := fence()
	next.Epoch = 8
	artifact, err := h.bridge.Artifact("later", next, recalled(t))
	if err != nil {
		t.Fatal(err)
	}
	return artifact.SourceRefs
}

// TestMergedReferencesStayComplete covers contexty, which merges the references of
// summarized messages and drops repetitions.
func TestMergedReferencesStayComplete(t *testing.T) {
	// Arrange: two recalls of one epoch share a record, the third is newer.
	h := newHost(t, nil)
	first := h.artifact(t, recalled(t)).SourceRefs
	value := recalled(t)
	value.Projections[0].RecordID = "c"
	second := h.artifact(t, value).SourceRefs
	host := contexty.SourceRef{Kind: "host", ID: "x"}
	inputs := []contexty.Message{
		{ID: "1", SourceRefs: append(slices.Clone(first), host)},
		{ID: "2", SourceRefs: append(slices.Clone(second), host)},
		{ID: "3", SourceRefs: slices.Concat(later(t, h), first)},
	}
	// Act.
	summary, _, err := contexty.LabelProjection{}.Project(t.Context(), inputs,
		contexty.Message{ID: "summary"}, contexty.Descriptor{ID: "summary", Revision: "1"})
	if err != nil {
		t.Fatal(err)
	}
	merged, mergedErr := h.bridge.Lineage(summary.SourceRefs)
	repeated, repeatedErr := h.bridge.Lineage(slices.Concat(first, second, first, second))
	// Assert.
	want := []memy.RevisionRef{{RecordID: "a", Revision: 1}, {RecordID: "b", Revision: 1}, {RecordID: "c", Revision: 1}}
	if mergedErr != nil || !slices.Equal(merged, want) || repeatedErr != nil || !slices.Equal(repeated, want) {
		t.Fatalf("merged=%v %v repeated=%v %v", merged, mergedErr, repeated, repeatedErr)
	}
	for record, depends := range map[string]bool{"a": true, "b": true, "c": true, "unrelated": false} {
		if h.bridge.DependsOn(summary.SourceRefs, memy.PurgeBatch{
			Scope: scope(), Epoch: 9, Selector: memy.Selector{Kind: memy.SelectRecord}, Records: []string{record},
		}) != depends {
			t.Errorf("record %s: depends is not %v", record, depends)
		}
	}
}

// sealed closes references with a correct checksum, written out as the format defines it.
func sealed(namespace, epoch string, refs ...contexty.SourceRef) []contexty.SourceRef {
	refs = append(refs, contexty.SourceRef{Namespace: namespace, Kind: memycontexty.KindEpoch, CheckpointID: epoch})
	var text strings.Builder
	for _, ref := range refs {
		for _, part := range []string{ref.Namespace, ref.Kind, ref.ID, ref.CheckpointID} {
			fmt.Fprintf(&text, "%d:%s", len(part), part)
		}
	}
	for i := range refs {
		refs[i].URI = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text.String())))
	}
	return refs
}

// TestChecksumDoesNotReplaceValidation covers values that this package never writes.
func TestChecksumDoesNotReplaceValidation(t *testing.T) {
	key := scope().Key()
	revision := func(record, number string) contexty.SourceRef {
		return contexty.SourceRef{Namespace: key, Kind: memycontexty.KindRevision, ID: record, CheckpointID: number}
	}
	source := contexty.SourceRef{Namespace: key, Kind: memycontexty.KindSource, ID: "s", CheckpointID: "1"}
	h := newHost(t, nil)
	batch := memy.PurgeBatch{Scope: scope(), Epoch: 1, Records: []string{"unrelated"}}
	// Arrange, act and assert: the format itself is accepted.
	good := sealed(key, "3", revision("a", "1"), source)
	if lineage, err := h.bridge.Lineage(good); err != nil || len(lineage) != 1 || h.bridge.DependsOn(good, batch) {
		t.Fatalf("lineage=%v err=%v", lineage, err)
	}
	for name, refs := range map[string][]contexty.SourceRef{
		"no revision":         sealed(key, "3", source),
		"empty group":         sealed(key, "3"),
		"zero revision":       sealed(key, "3", revision("a", "0")),
		"padded revision":     sealed(key, "3", revision("a", "01")),
		"impossible revision": sealed(key, "3", revision("a", "9223372036854775808")),
		"no record":           sealed(key, "3", revision("", "1")),
		"padded epoch":        sealed(key, "03", revision("a", "1")),
		"impossible epoch":    sealed(key, "9223372036854775808", revision("a", "1")),
	} {
		if lineage, err := h.bridge.Lineage(refs); lineage != nil || !errors.Is(err, memy.ErrSchema) ||
			!h.bridge.DependsOn(refs, batch) {
			t.Errorf("%s: lineage=%v err=%v", name, lineage, err)
		}
	}
	// A scope that memy refuses cannot name a group, although its checksum is right.
	for _, namespace := range []string{"", "x", "{}", " " + key, memy.Scope{}.Key()} {
		if !h.bridge.DependsOn(sealed(namespace, "3", revision("a", "1")), batch) {
			t.Errorf("namespace %q is trusted", namespace)
		}
	}
}

func TestUnclosedGroupAtTheEnd(t *testing.T) {
	// Arrange: the message was cut, so no epoch closes its last group.
	h := newHost(t, nil)
	cut := slices.Concat(later(t, h), h.artifact(t, recalled(t)).SourceRefs[:3])
	batch := memy.PurgeBatch{Scope: scope(), Epoch: 1, Records: []string{"unrelated"}}
	// Act.
	lineage, err := h.bridge.Lineage(cut)
	// Assert.
	if lineage != nil || !errors.Is(err, memy.ErrSchema) || !h.bridge.DependsOn(cut, batch) {
		t.Fatalf("lineage=%v err=%v", lineage, err)
	}
	// Assert: a batch of another scope is not the business of this bridge.
	batch.Scope.Subject = "other"
	if h.bridge.DependsOn(cut, batch) {
		t.Fatal("a batch of another scope removes the message")
	}
}

func TestStaleNeedsEveryCauseToBeKnown(t *testing.T) {
	for _, known := range []error{memy.ErrStaleInput, memy.ErrRevoked, memy.ErrNotFound, memy.ErrSourceUnavailable} {
		for _, proof := range []error{
			known, errors.Join(memy.ErrStaleInput, known), fmt.Errorf("check: %w", errors.Join(known, known)),
		} {
			if !memycontexty.Stale(proof) {
				t.Errorf("%v is a proof", proof)
			}
		}
		for _, other := range []error{
			errors.New("disk"), context.Canceled, context.DeadlineExceeded, memy.ErrUnavailable, memy.ErrMaintenance,
			memy.ErrUnauthorized, memy.ErrPolicyDenied, memy.ErrSchema, memy.ErrInvalid, memy.ErrScopeViolation,
		} {
			for _, doubt := range []error{
				other, errors.Join(known, other), errors.Join(other, known),
				errors.Join(memy.ErrStaleInput, fmt.Errorf("read: %w", errors.Join(known, other))),
			} {
				if memycontexty.Stale(doubt) {
					t.Errorf("%v proves nothing", doubt)
				}
			}
		}
	}
	if memycontexty.Stale(nil) || memycontexty.Stale(emptyError{}) {
		t.Error("no cause is no proof")
	}
}

type emptyError struct{}

func (emptyError) Error() string   { return "empty" }
func (emptyError) Unwrap() []error { return nil }

func TestMessageOfTwoScopes(t *testing.T) {
	// Arrange: the other scope has an older epoch and the same record names.
	h := newHost(t, nil)
	mine := h.artifact(t, recalled(t)).SourceRefs
	other := memy.EpochFence{Scope: scope(), Epoch: 1}
	other.Scope.Subject = "other"
	value := recalled(t)
	value.Projections[0].Scope = other.Scope
	artifact, err := newHost(t, func(c *hostConfig) { c.Scope = other.Scope }).bridge.Artifact("other", other, value)
	if err != nil {
		t.Fatal(err)
	}
	message := slices.Concat(artifact.SourceRefs, mine)
	batch := func(epoch memy.Version) memy.PurgeBatch {
		return memy.PurgeBatch{Scope: scope(), Epoch: epoch, Selector: memy.Selector{Kind: memy.SelectSubject}}
	}
	// Act and assert: only the epoch of the purged scope decides.
	if h.bridge.DependsOn(message, batch(epoch)) || !h.bridge.DependsOn(message, batch(epoch+1)) {
		t.Fatal("the epoch of another scope decides")
	}
	if h.bridge.DependsOn(artifact.SourceRefs, batch(epoch+1)) ||
		h.bridge.DependsOn(artifact.SourceRefs, memy.PurgeBatch{Scope: scope(), Records: []string{"a"}}) {
		t.Fatal("a message of another scope is removed")
	}
	if lineage, lineageErr := h.bridge.Lineage(
		message,
	); lineage != nil ||
		!errors.Is(lineageErr, memy.ErrScopeViolation) {
		t.Fatalf("lineage=%v err=%v", lineage, lineageErr)
	}
}

func TestLineageOfMessage(t *testing.T) {
	// Arrange: a message repeats two artifacts and keeps a reference of the host.
	h := newHost(t, nil)
	refs := h.artifact(t, recalled(t)).SourceRefs
	later := fence()
	later.Epoch = 8
	artifact, err := h.bridge.Artifact("later", later, recalled(t))
	if err != nil {
		t.Fatal(err)
	}
	newer := artifact.SourceRefs
	host := contexty.SourceRef{Namespace: "files", Kind: "host.document", ID: "1", CheckpointID: "draft"}
	message := slices.Concat(newer, []contexty.SourceRef{host}, refs)
	// Act.
	lineage, err := h.bridge.Lineage(message)
	// Assert: each revision appears once, and the oldest epoch decides about deletion.
	if err != nil ||
		!slices.Equal(lineage, []memy.RevisionRef{{RecordID: "a", Revision: 1}, {RecordID: "b", Revision: 1}}) {
		t.Fatalf("lineage=%v err=%v", lineage, err)
	}
	if !h.bridge.DependsOn(message, memy.PurgeBatch{
		Scope: scope(), Epoch: 4, Selector: memy.Selector{Kind: memy.SelectScope},
	}) {
		t.Fatal("the older part of the message survives")
	}
	message[0].Namespace = "foreign"
	if foreign, foreignErr := h.bridge.Lineage(
		message,
	); foreign != nil ||
		!errors.Is(foreignErr, memy.ErrScopeViolation) {
		t.Fatalf("foreign=%v err=%v", foreign, foreignErr)
	}
}

func TestArtifactRefusesUnusableFence(t *testing.T) {
	// Arrange.
	foreign := fence()
	foreign.Scope.Subject = "other"
	impossible := fence()
	impossible.Epoch = memy.MaxVersion + 1
	h, value := newHost(t, nil), recalled(t)
	// Act.
	got, err := h.bridge.Artifact("id", foreign, value)
	damaged, damagedErr := h.bridge.Artifact("id", impossible, value)
	// Assert.
	if !errors.Is(err, memy.ErrScopeViolation) || !reflect.DeepEqual(got, contexty.ContextArtifact{}) {
		t.Fatalf("artifact=%+v err=%v", got, err)
	}
	if !errors.Is(damagedErr, memy.ErrInvalid) || !reflect.DeepEqual(damaged, contexty.ContextArtifact{}) {
		t.Fatalf("artifact=%+v err=%v", damaged, damagedErr)
	}
}

func TestSharedSourceIsNamedOnce(t *testing.T) {
	// Arrange: two selected records rest on one source.
	value := recalled(t)
	second := value.Projections[0]
	second.RecordID = "c"
	value.Projections = append(value.Projections, second)
	value.Progress.ReturnedCandidates++
	value.Progress.CanonicalChecked++
	h := newHost(t, nil)
	// Act.
	artifact := h.artifact(t, value)
	_, err := h.bridge.Read(artifact)
	// Assert.
	sources := 0
	for _, ref := range artifact.SourceRefs {
		if ref.Kind == memycontexty.KindSource {
			sources++
		}
	}
	if err != nil || sources != 1 {
		t.Fatalf("sources=%d err=%v", sources, err)
	}
}
