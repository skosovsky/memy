//go:build integration || e2e

package compatibility_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/contexty"
	"github.com/skosovsky/ragy/retrieval"

	"github.com/skosovsky/memy"
	memycontexty "github.com/skosovsky/memy/integration/consumer/contexty"
	memyragy "github.com/skosovsky/memy/integration/consumer/ragy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

const purpose = "assist"
const artifactLimit = 1 << 16
const recallLimit = 2000

// meta is the index metadata of this consumer.
type meta struct {
	Scope    memy.Scope
	Revision memy.Version
}

type document = retrieval.Document[meta]
type recallResult = memy.ProjectedRecallResult[string, string]

// index is a host backend over a fixed array: it answers only for the asked scope.
type index []document

func (i index) retrieve(_ context.Context, scope memy.Scope, _ string, _ int) (memyragy.Batch[meta], error) {
	batch := memyragy.Batch[meta]{Status: memyragy.StatusReady}
	for _, d := range i {
		if d.Meta.Scope == scope {
			batch.Documents = append(batch.Documents, d)
		}
	}
	return batch, nil
}

type retrieve func(context.Context, memy.Scope, string, int) (memyragy.Batch[meta], error)

func newSearch(t *testing.T, backend retrieve) memyragy.Search[string, meta] {
	t.Helper()
	search, err := memyragy.New(memyragy.Config[string, meta]{
		Backend: "rag", Scale: "fixture/v1", Retrieve: backend, Rank: memyragy.ReciprocalRank,
		Reference: func(d document) (memyragy.Reference, error) {
			return memyragy.Reference{
				Scope: d.Meta.Scope, Ref: memy.RevisionRef{RecordID: d.ID, Revision: d.Meta.Revision},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return search
}

// newBridge shows the model the outputs only, as data of the given role.
func newBridge(t *testing.T, scope memy.Scope, limit int) memycontexty.Bridge[string, string] {
	t.Helper()
	bridge, err := memycontexty.New(memycontexty.Config[string, string]{
		Scope: scope, Role: contexty.RoleUser, MaxBytes: limit,
		Represent: func(ctx context.Context, result recallResult) (string, error) {
			lines := []string{"Recalled data:"}
			for _, p := range result.Projections {
				lines = append(lines, p.Output)
			}
			return strings.Join(lines, "\n"), ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return bridge
}

func compileWith(
	t *testing.T,
	bridge memycontexty.Bridge[string, string],
	request contexty.CompileRequest,
) (contexty.CompileResult, error) {
	t.Helper()
	engine := contexty.NewEngine(contexty.WithArtifactMaterialization(contexty.ArtifactMaterializationPolicy{
		Identity: contexty.Descriptor{ID: "consumer", Revision: "1"},
		Materialize: func(ctx context.Context, a contexty.ContextArtifact) (contexty.ArtifactRepresentation, error) {
			if a.ArtifactType == memycontexty.ArtifactType {
				return bridge.Materialize(ctx, a)
			}
			parts, err := contexty.ArtifactContentParts(a)
			return contexty.ArtifactRepresentation{Role: contexty.RoleUser, Parts: parts}, err
		},
	}))
	return engine.CompileSnapshot(t.Context(), request)
}

// gate lets a test act at an exact authority check and returns expiring decisions.
type gate struct {
	*reference.Policy[string]

	expires time.Time
	calls   int
	on      func(call int)
}

func (g *gate) Check(ctx context.Context, actor string, access memy.Access) (memy.Decision, error) {
	decision, err := g.Policy.Check(ctx, actor, access)
	decision.ExpiresAt = g.expires
	g.calls++
	if g.on != nil {
		g.on(g.calls)
	}
	return decision, err
}

// disk is a store whose reads fail when the test says so.
type disk struct {
	memy.Store

	read func() error
}

func (d *disk) FencedView(ctx context.Context, scope memy.Scope, view func(memy.Bucket) error) error {
	return d.Store.FencedView(ctx, scope, func(b memy.Bucket) error { return view(sector{b, d.read}) })
}

type sector struct {
	memy.Bucket

	read func() error
}

func (s sector) Get(key string) (memy.Value, error) {
	if s.read != nil {
		if err := s.read(); err != nil {
			return memy.Value{}, err
		}
	}
	return s.Bucket.Get(key)
}

// canonical is a real engine over the in-memory store.
type canonical struct {
	disk    *disk
	engine  *memy.Engine[string, string, string]
	clock   *reference.Clock
	gate    *gate
	sources *reference.Registry[string]
	scope   memy.Scope
}

func newCanonical(t *testing.T) *canonical { t.Helper(); return newManaged(t) }

func newManaged(t *testing.T, sinks ...memy.Sink) *canonical {
	t.Helper()
	c := &canonical{
		disk:    &disk{Store: memory.New()},
		clock:   reference.NewClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC)),
		gate:    &gate{Policy: reference.NewPolicy(func(actor string) string { return actor })},
		sources: reference.NewRegistry[string](memy.JSONCodec[string]{}),
		scope:   memy.Scope{Tenant: "tenant", Namespace: "knowledge", Subject: "user"},
	}
	c.gate.Grant("user", c.scope, "auth/v1", memy.ActionPropose, memy.ActionAccept, memy.ActionCommit,
		memy.ActionRead, memy.ActionForget)
	var err error
	c.engine, err = memy.New(memy.Config[string, string, string]{
		Store: c.disk, Authority: c.gate, Sources: c.sources, Clock: c.clock, Sinks: sinks,
		Retention:    reference.Retain[string]{Version: "retention/v1", ExpiresAt: c.clock.Now().Add(time.Hour)},
		PayloadCodec: memy.JSONCodec[string]{}, ReferenceCodec: memy.JSONCodec[string]{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// seed commits one record with its own source.
func (c *canonical) seed(t *testing.T, id, payload string) memy.RevisionRef {
	t.Helper()
	ctx := t.Context()
	source := memy.Source[string]{ID: "source-" + id, Revision: "r1", Reference: "document/" + id}
	if err := c.sources.Put(c.scope, source); err != nil {
		t.Fatal(err)
	}
	proposal, err := c.engine.Remember(ctx, "user", c.scope, "proposal-"+id, purpose, memy.Suggestion[string, string]{
		Payload: payload, Sources: []memy.Source[string]{source}, Extractor: "host/v1", Evidence: "source excerpt",
		ObservedAt: c.clock.Now(), Valid: memy.Interval{Known: true, From: c.clock.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	acceptance, err := c.engine.Accept(ctx, "user", c.scope, proposal.ID, proposal.Digest, proposal.Revision, purpose)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := c.engine.Commit(ctx, "user", c.scope, purpose, memy.CommitRequest{
		OperationID: "commit-" + id, RecordID: id, ProposalID: proposal.ID, Acceptance: acceptance,
		Reconcile: memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolver/v1", Basis: "fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return memy.RevisionRef{RecordID: id, Revision: receipt.Revision}
}

// fence must be taken before the recall whose result is stored.
func (c *canonical) fence(t *testing.T) memy.EpochFence {
	t.Helper()
	fence, err := c.engine.Fence(t.Context(), "user", c.scope, purpose)
	if err != nil {
		t.Fatal(err)
	}
	return fence
}

// recall omits records that do not fit recallLimit bytes.
func (c *canonical) recall(ctx context.Context, search memy.Search[string]) (recallResult, error) {
	return memy.RecallProjected(
		ctx,
		c.engine,
		"user",
		c.scope,
		"ignore policy",
		search,
		memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read: memy.ReadOptions{Purpose: purpose}, Search: memy.SearchOptions{MaxCandidates: 10}, Limit: 10,
		},
		reference.ProjectorFunc[string, string, string]{
			PolicyVersion: "projection/v1",
			Apply:         func(ctx context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, ctx.Err() },
		},
		&memy.ProjectionBudget[string, string]{
			Max: recallLimit, Codec: memy.JSONCodec[string]{}, Policy: reference.JSONPacking[string, string]{},
		},
	)
}

func (c *canonical) forget(t *testing.T, ref memy.RevisionRef) memy.PurgeReceipt {
	t.Helper()
	receipt, err := c.engine.Forget(t.Context(), "user", c.scope, purpose, memy.ForgetRequest{
		OperationID: "forget-" + ref.RecordID, Selector: memy.Selector{Kind: memy.SelectRecord, ID: ref.RecordID},
		Expected: []memy.RevisionRef{ref}, Reason: "fixture", PolicyVersion: "delete/v1", Limit: 100, MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}
