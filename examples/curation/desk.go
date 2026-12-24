package main

import (
	"context"
	"errors"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/reference"
)

const (
	owner        = "client-manager"
	guest        = "guest"
	helping      = "help the client"
	purgeLimit   = 64
	purgeBytes   = 64 << 20
	maxBody      = 1 << 20
	callsTopic   = "calls"
	addressTopic = "address"
	callFirst    = "call before delivery"
)

// Preference is a typed statement about a client. A prohibition and an
// exception are separate fields, so that a check can compare them.
type Preference struct {
	Topic  string `json:"topic"`
	Rule   string `json:"rule"`
	Not    bool   `json:"not,omitempty"`
	Except string `json:"except,omitempty"`
}

type (
	record     = memy.Record[Preference, string]
	suggestion = memy.Suggestion[Preference, string]
	proposal   = memy.Proposal[Preference, string]
	merged     = memy.MergeResult[Preference, string]
	delivery   = memy.ProjectedRecallResult[Preference, string]
)

// desk is the application side of one scope.
type desk struct {
	engine  *memy.Engine[Preference, string, string]
	policy  *reference.Policy[string]
	sources *reference.Registry[string]
	clock   *reference.Clock
	copies  *checkpoint.Store
	scope   memy.Scope
}

func newDesk(store memy.Store, copies *checkpoint.Store) (desk, error) {
	d := desk{
		policy:  reference.NewPolicy(func(actor string) string { return actor }),
		sources: reference.NewRegistry(memy.JSONCodec[string]{}),
		clock:   reference.NewClock(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)),
		copies:  copies,
		scope:   memy.Scope{Tenant: "delivery", Namespace: "preferences", Subject: "client-1"},
	}
	engine, err := memy.New(memy.Config[Preference, string, string]{
		Store:          store,
		Authority:      d.policy,
		Sources:        d.sources,
		Clock:          d.clock,
		Retention:      reference.Retain[Preference]{Version: "retention/v1"},
		PayloadCodec:   memy.JSONCodec[Preference]{},
		ReferenceCodec: memy.JSONCodec[string]{},
		Sinks:          []memy.Sink{copies},
	})
	d.engine = engine
	d.policy.Grant(owner, d.scope, "rights/v1", memy.ActionRead, memy.ActionPropose, memy.ActionAccept,
		memy.ActionCommit, memy.ActionForget, memy.ActionConsolidate)
	return d, err
}

func message(id string) memy.Source[string] {
	return memy.Source[string]{ID: "message/" + id, Revision: "1", Reference: "chat://" + id}
}

// statement is one observation. It keeps its own time, so that sending it again
// after a lost reply is the same operation. A zero previous revision means a new record.
type statement struct {
	source, id string
	text       Preference
	previous   memy.Version
	at         time.Time
}

// observe records a reviewed observation.
func (d desk) observe(ctx context.Context, s statement) (memy.RevisionRef, error) {
	if err := d.sources.Put(d.scope, message(s.source)); err != nil {
		return memy.RevisionRef{}, err
	}
	saved, err := d.engine.Remember(ctx, owner, d.scope, "remember-"+s.source, helping, suggestion{
		Payload: s.text, Sources: []memy.Source[string]{message(s.source)},
		Evidence: "the client's own words", Extractor: "manual/v1", ObservedAt: s.at,
	})
	if err != nil {
		return memy.RevisionRef{}, err
	}
	reconcile := memy.Reconciliation{Mode: memy.Append, PolicyVersion: "preferences/v1", Basis: "a new statement"}
	if s.previous != 0 {
		reconcile.Mode, reconcile.Basis = memy.Supersede, "the client corrected the statement"
		reconcile.Related = []memy.RevisionRef{{RecordID: s.id, Revision: s.previous}}
	}
	return d.approve(ctx, "commit-"+s.source, s.id, s.previous, saved, reconcile)
}

// approve is an explicit decision about one proposal.
func (d desk) approve(
	ctx context.Context, operation, id string, expected memy.Version, p proposal, r memy.Reconciliation,
) (memy.RevisionRef, error) {
	acceptance, err := d.engine.Accept(ctx, owner, d.scope, p.ID, p.Digest, p.Revision, helping)
	if err != nil {
		return memy.RevisionRef{}, err
	}
	receipt, err := d.engine.Commit(ctx, owner, d.scope, helping, memy.CommitRequest{
		OperationID: operation,
		ProposalID:  p.ID,
		Acceptance:  acceptance,
		RecordID:    id,
		Expected:    expected,
		Reconcile:   r,
	})
	return memy.RevisionRef{RecordID: receipt.RecordID, Revision: receipt.Revision}, err
}

func (d desk) get(ctx context.Context, id string) (record, error) {
	return d.engine.Get(ctx, owner, d.scope, id, memy.ReadOptions{Purpose: helping})
}

func (d desk) forget(ctx context.Context, operation string, selector memy.Selector) error {
	request := memy.ForgetRequest{
		OperationID: operation, Selector: selector, Reason: "the client asked", PolicyVersion: "deletion/v1",
		Limit: purgeLimit, MaxBytes: purgeBytes,
	}
	for {
		receipt, err := d.engine.Forget(ctx, owner, d.scope, helping, request)
		if err != nil || receipt.State == memy.PurgeComplete {
			return err
		}
		if receipt.State != memy.RevocationCommitted {
			return errors.New("curation: the cleanup is pending, repeat the same operation")
		}
	}
}
