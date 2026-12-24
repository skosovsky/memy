//go:build e2e

package compatibility_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/skosovsky/contexty"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/examples/managed-projections/host"
	memycontexty "github.com/skosovsky/memy/integration/consumer/contexty"
	"github.com/skosovsky/memy/reference"
)

// bodyLimit fits the short record and the omission of the long one.
const bodyLimit = 1400

func contextID(scope memy.Scope) string { return scope.Key() + "/checkpoint" }

// conversation is the outer representation this host chose: one contexty
// artifact that holds the complete JSON body.
type conversation struct {
	state  contexty.ConversationSnapshot
	result host.Result
}

// decodeConversation checks the outer snapshot and the nested body from the same
// bytes. The lineage belongs to the checkpoint key, so it binds the nested body.
func (f *contextFixture) decodeConversation(
	scope memy.Scope, lineage []memy.RevisionRef, data []byte,
) (conversation, error) {
	if len(data) > host.MaxBodyBytes {
		return conversation{}, memy.ErrBudget
	}
	codec := contexty.ConversationCodec{}
	state, err := codec.Decode(data)
	if err != nil {
		return conversation{}, errors.Join(memy.ErrSchema, err)
	}
	artifacts := state.Artifacts()
	if len(artifacts) != 1 || artifacts[0].ID != contextID(scope) {
		return conversation{}, memy.ErrSchema
	}
	read, err := f.bridge.Read(artifacts[0])
	if err != nil {
		return conversation{}, err
	}
	// The codec ignores unknown fields and allows messages and untracked metadata.
	// Accept only the bytes of a state with this one artifact.
	only, err := f.bridge.Artifact(contextID(scope), read.Fence, read.Result)
	if err != nil {
		return conversation{}, errors.Join(memy.ErrSchema, err)
	}
	written, err := codec.Encode(contexty.EmptyState().WithArtifact(only))
	if err != nil || !bytes.Equal(written, data) || !sameRefs(read.Lineage, lineage) {
		return conversation{}, errors.Join(memy.ErrSchema, err)
	}
	return conversation{state: state, result: read.Result}, nil
}

// sameRefs ignores order: the checkpoint store sorts the lineage.
func sameRefs(a, b []memy.RevisionRef) bool {
	compare := func(x, y memy.RevisionRef) int {
		return cmp.Or(cmp.Compare(x.RecordID, y.RecordID), cmp.Compare(x.Revision, y.Revision))
	}
	return slices.Equal(slices.SortedFunc(slices.Values(a), compare), slices.SortedFunc(slices.Values(b), compare))
}

func encodeConversation(t *testing.T, artifact contexty.ContextArtifact) []byte {
	t.Helper()
	data, err := contexty.ConversationCodec{}.Encode(contexty.EmptyState().WithArtifact(artifact))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// compiler counts materializations, so a refused checkpoint can be shown to reach none.
type compiler struct {
	engine *contexty.Engine
	calls  int
}

func newCompiler(bridge memycontexty.Bridge[string, string]) *compiler {
	c := &compiler{}
	c.engine = contexty.NewEngine(contexty.WithArtifactMaterialization(contexty.ArtifactMaterializationPolicy{
		Identity: contexty.Descriptor{ID: "host-data", Revision: "1"},
		Materialize: func(ctx context.Context, a contexty.ContextArtifact) (contexty.ArtifactRepresentation, error) {
			c.calls++
			return bridge.Materialize(ctx, a)
		},
	}))
	return c
}

func (c *compiler) compile(t *testing.T, artifacts []contexty.ContextArtifact) contexty.ContextArtifact {
	t.Helper()
	compiled, err := c.engine.CompileSnapshot(t.Context(), contexty.CompileRequest{
		CompilationID: "managed", TurnID: "turn", Artifacts: artifacts,
	})
	if err != nil || len(compiled.Artifacts) != 1 {
		t.Fatalf("compile=%+v err=%v", compiled, err)
	}
	return compiled.Artifacts[0]
}

// contextFixture stores a compiled context that selects "record" and omits "large".
type contextFixture struct {
	session  *host.Session
	scope    memy.Scope
	compiler *compiler
	bridge   memycontexty.Bridge[string, string]
	refs     []memy.RevisionRef
	fence    memy.EpochFence
	body     envelope.Copy
	artifact contexty.ContextArtifact
}

func newContextFixture(t *testing.T) *contextFixture {
	t.Helper()
	session, err := host.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	f := &contextFixture{session: session, scope: memy.Scope{Tenant: "tenant", Namespace: "knowledge", Subject: "user"}}
	f.bridge = newBridge(t, f.scope, host.MaxBodyBytes)
	f.compiler = newCompiler(f.bridge)
	if err = session.Provision(f.scope); err != nil {
		t.Fatal(err)
	}
	var docs index
	for i, value := range []string{"canonical knowledge", strings.Repeat("large ", bodyLimit)} {
		ref, seedErr := session.Seed(t.Context(), f.scope, []string{"record", "large"}[i], value)
		if seedErr != nil {
			t.Fatal(seedErr)
		}
		f.refs = append(f.refs, ref)
		docs = append(docs, document{
			ID:      ref.RecordID,
			Content: "hostile index payload",
			Rank:    5 + i,
			Meta:    meta{Scope: f.scope, Revision: ref.Revision},
		})
	}
	if f.fence, err = session.Engine.Fence(t.Context(), "reader", f.scope, host.Purpose); err != nil {
		t.Fatal(err)
	}
	result, err := memy.RecallProjected(t.Context(), session.Engine, "reader", f.scope, "query",
		newSearch(t, docs.retrieve),
		memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: host.Purpose},
			Search: memy.SearchOptions{MaxCandidates: 10}, Limit: 10,
		},
		reference.ProjectorFunc[string, string, string]{
			PolicyVersion: "projection",
			Apply:         func(ctx context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, ctx.Err() },
		},
		&memy.ProjectionBudget[string, string]{
			Max: bodyLimit, Codec: memy.JSONCodec[string]{}, Policy: reference.JSONPacking[string, string]{},
		},
	)
	if err != nil || len(result.Projections) != 1 || len(result.Omissions) != 1 {
		t.Fatalf("recall=%+v err=%v", result, err)
	}
	if f.body, err = envelope.PrepareJSON(f.scope, result, host.MaxBodyBytes); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.body.Lineage, f.refs) {
		t.Fatalf("lineage=%v", f.body.Lineage)
	}
	artifact, err := f.bridge.Artifact(contextID(f.scope), f.fence, result)
	if err != nil {
		t.Fatal(err)
	}
	f.artifact = f.compiler.compile(t, []contexty.ContextArtifact{artifact})
	return f
}

func (f *contextFixture) put(t *testing.T, handle string, data []byte) string {
	t.Helper()
	var key string
	err := f.session.Engine.WithDerivedWrite(t.Context(), "reader", f.fence, host.Purpose, f.body.Lineage,
		func(ctx context.Context) error {
			var writeErr error
			key, writeErr = f.session.Checkpoints.Put(ctx, f.fence,
				checkpoint.Artifact{Scope: f.scope, Handle: handle, Lineage: f.body.Lineage, Data: data})
			return writeErr
		})
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// restore compiles only a delivered checkpoint.
func (f *contextFixture) restore(t *testing.T, key string) (conversation, error) {
	t.Helper()
	got, err := checkpoint.ReadValidated(t.Context(), f.session.Checkpoints, f.session.Engine, "reader", f.scope,
		host.Purpose, key, f.decodeConversation)
	if err != nil {
		if got.Data != nil || len(got.Value.result.Projections) != 0 {
			t.Fatalf("data with error: %s", got.Data)
		}
		return conversation{}, err
	}
	f.compiler.compile(t, got.Value.state.Artifacts())
	return got.Value, nil
}

func TestE2EPersistentCompiledContextManagedForget(t *testing.T) {
	// Arrange: the consumer stores a compiled artifact whose text is the full body.
	f := newContextFixture(t)
	key := f.put(t, "context-checkpoint", encodeConversation(t, f.artifact))
	// Act: restore, then revoke only the omitted record with a failing sink.
	restored, err := f.restore(t, key)
	if err != nil {
		t.Fatal(err)
	}
	compiled := f.compiler.calls
	f.session.Checkpoints.FailPurge(errors.New("host storage offline"))
	pending, pendingErr := f.session.Forget(t.Context(), f.scope, f.refs[1])
	_, revokedErr := f.restore(t, key)
	f.session.Checkpoints.FailPurge(nil)
	complete, completeErr := f.session.Forget(t.Context(), f.scope, f.refs[1])
	_, removedErr := f.session.Checkpoints.Load(t.Context(), f.scope, key)
	_, after, afterErr := f.session.Prepare(t.Context(), f.scope, f.refs, 0)
	// Assert: evidence survives, the revoked copy is never compiled, the selected record stays.
	projection := restored.result.Projections[0]
	if projection.Output != "canonical knowledge" || projection.Trust != "data" ||
		projection.Retrieval.Signals[0].Score.Present || projection.Retrieval.Signals[0].Rank != 5 ||
		restored.result.Omissions[0].Ref != f.refs[1] {
		t.Fatalf("restored=%+v", restored.result)
	}
	if pendingErr != nil || pending.State == memy.PurgeComplete || revokedErr == nil || f.compiler.calls != compiled {
		t.Fatalf("pending=%+v err=%v read=%v compiled=%d", pending, pendingErr, revokedErr, f.compiler.calls)
	}
	if completeErr != nil || complete.State != memy.PurgeComplete || !errors.Is(removedErr, memy.ErrNotFound) {
		t.Fatalf("complete=%+v err=%v load=%v", complete, completeErr, removedErr)
	}
	if afterErr != nil || len(after.Projections) != 1 || after.Projections[0].RecordID != "record" {
		t.Fatalf("after=%+v err=%v", after, afterErr)
	}
}

func TestE2EChangedConversationIsNeverCompiled(t *testing.T) {
	// Arrange: all records stay current and the outer lineage and key are correct.
	f := newContextFixture(t)
	omissions := bytes.Index(f.body.Data, []byte(`"omissions":[`))
	if omissions < 0 {
		t.Fatal("no omissions")
	}
	nested := func(text string) []byte {
		artifact := f.artifact.Clone()
		artifact.Payload = contexty.JSONPayload(text)
		return encodeConversation(t, artifact)
	}
	body := string(f.body.Data)
	foreign := f.artifact.Clone()
	foreign.ID = "other/checkpoint"
	second := contexty.NewMemoryBlock("second", contexty.TextPayload("untracked"))
	two, err := contexty.ConversationCodec{}.Encode(
		contexty.EmptyState().WithArtifacts([]contexty.ContextArtifact{f.artifact, second.ContextArtifact}),
	)
	if err != nil {
		t.Fatal(err)
	}
	extra := func(edit func(*contexty.ContextArtifact)) []byte {
		artifact := f.artifact.Clone()
		edit(&artifact)
		return encodeConversation(t, artifact)
	}
	valid := encodeConversation(t, f.artifact)
	compiled := f.compiler.calls
	for name, data := range map[string][]byte{
		"nested body lost the omission": nested(body[:omissions] + `"omissions":[]}`),
		"nested body has a new reason":  nested(strings.Replace(body, `"oversized"`, `"other"`, 1)),
		"nested body of another scope":  nested(strings.Replace(body, `"tenant":"tenant"`, `"tenant":"x"`, 1)),
		"nested text is not a body":     nested(`"canonical knowledge"`),
		"body without a conversation":   f.body.Data,
		"foreign artifact":              encodeConversation(t, foreign),
		"text beside the body":          extra(func(a *contexty.ContextArtifact) { a.Payload.Text = "untracked" }),
		"lost reference to the omission": extra(func(a *contexty.ContextArtifact) {
			a.SourceRefs = slices.Delete(a.SourceRefs, 1, 2)
		}),
		"untracked owner": extra(func(a *contexty.ContextArtifact) { a.OwnerRef = &contexty.SourceRef{ID: "untracked"} }),
		"binary beside the body": extra(func(a *contexty.ContextArtifact) {
			a.Payload.Binary, a.Payload.MIMEType = []byte("untracked"), "application/octet-stream"
		}),
		"untracked type":              extra(func(a *contexty.ContextArtifact) { a.ArtifactType = "untracked" }),
		"second artifact":             two,
		"message beside the artifact": bytes.Replace(valid, []byte(`"segments":{}`), []byte(`"segments":{"history":[]}`), 1),
		"unknown outer field":         bytes.Replace(valid, []byte("{"), []byte(`{"extra":1,`), 1),
		"truncated":                   valid[:len(valid)-1],
		"over the limit":              append(bytes.Clone(valid), bytes.Repeat([]byte(" "), host.MaxBodyBytes)...),
	} {
		t.Run(name, func(t *testing.T) {
			if bytes.Equal(data, valid) {
				t.Fatal("edit does not apply")
			}
			key := f.put(t, name, data)
			// Act.
			_, readErr := f.restore(t, key)
			_, loadErr := f.session.Checkpoints.Load(t.Context(), f.scope, key)
			// Assert.
			if readErr == nil || f.compiler.calls != compiled || !errors.Is(loadErr, memy.ErrNotFound) {
				t.Fatalf("read=%v load=%v compiled=%d", readErr, loadErr, f.compiler.calls)
			}
		})
	}
	// The unchanged conversation is still delivered.
	if _, err = f.restore(t, f.put(t, "valid", valid)); err != nil || f.compiler.calls == compiled {
		t.Fatalf("valid err=%v compiled=%d", err, f.compiler.calls)
	}
}
