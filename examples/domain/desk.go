package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

const (
	supportPurpose = "support"
	forgetLimit    = 2 // small on purpose: the cleanup takes several calls
	forgetBytes    = 64 << 20
)

// desk is the application side of one scope.
type desk[P, R any] struct {
	engine  *memy.Engine[P, R, Employee]
	sources *reference.Registry[R]
	scope   memy.Scope
	who     Employee
	purpose string
}

// newDesk connects the seven ports. The engine calls Authority, Sources, Clock,
// Retention and both codecs while a store transaction is open. They work on
// local data that the application loaded before the call. A network request
// would hold the transaction, and a call to the same Store can block forever.
func newDesk[P, R any](
	store memy.Store, scope memy.Scope, payload memy.Codec[P], ref memy.Codec[R],
) (desk[P, R], error) {
	sources := reference.NewRegistry(ref)
	engine, err := memy.New(memy.Config[P, R, Employee]{
		// Store keeps records and runs transactions.
		Store: store,
		// Authority checks a local table of rights.
		Authority: staff{operator: "employee-57"},
		// Sources checks a local registry of known source revisions.
		Sources: sources,
		// Clock returns the time at once.
		Clock: reference.NewClock(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)),
		// Retention applies a rule already held in memory.
		Retention: reference.Retain[P]{Version: "retention/v1"},
		// The codecs convert values and carry the version of their meaning.
		PayloadCodec:   payload,
		ReferenceCodec: ref,
	})
	return desk[P, R]{
		engine: engine, sources: sources, scope: scope,
		who: Employee{ID: operator}, purpose: supportPurpose,
	}, err
}

func (d desk[P, R]) get(ctx context.Context, id string) (memy.Record[P, R], error) {
	return d.engine.Get(ctx, d.who, d.scope, id, memy.ReadOptions{Purpose: d.purpose})
}

func (d desk[P, R]) remember(
	ctx context.Context, operation string, note memy.Suggestion[P, R],
) (memy.Proposal[P, R], error) {
	return d.engine.Remember(ctx, d.who, d.scope, operation, d.purpose, note)
}

// approve is the decision of the application. Only its Commit creates a record.
func (d desk[P, R]) approve(
	ctx context.Context, operation string, p memy.Proposal[P, R], target memy.CommitTarget,
) (memy.CommitReceipt, error) {
	acceptance, err := d.engine.Accept(ctx, d.who, d.scope, p.ID, p.Digest, p.Revision, d.purpose)
	if err != nil {
		return memy.CommitReceipt{}, err
	}
	return d.engine.Commit(ctx, d.who, d.scope, acceptance.Purpose, memy.CommitRequest{
		OperationID: operation,
		ProposalID:  p.ID,
		Acceptance:  acceptance,
		RecordID:    target.RecordID,
		Expected:    target.Expected,
		Reconcile:   target.Reconcile,
	})
}

// record stores a note that corrects nothing.
func (d desk[P, R]) record(
	ctx context.Context, operation string, note memy.Suggestion[P, R],
) (memy.CommitReceipt, error) {
	proposal, err := d.remember(ctx, operation, note)
	if err != nil {
		return memy.CommitReceipt{}, err
	}
	return d.approve(ctx, "commit-"+operation, proposal, firstRecord(proposal))
}

// forgetSource withdraws a source in this scope and finishes the cleanup.
func (d desk[P, R]) forgetSource(ctx context.Context, operation, source string) error {
	request := memy.ForgetRequest{
		OperationID:   operation,
		Selector:      memy.Selector{Kind: memy.SelectSource, ID: source},
		Reason:        "the ticket was withdrawn",
		PolicyVersion: "deletion/v1",
		Limit:         forgetLimit,
		MaxBytes:      forgetBytes,
	}
	for {
		receipt, err := d.engine.Forget(ctx, d.who, d.scope, d.purpose, request)
		if err != nil {
			return err
		}
		if receipt.State == memy.PurgeComplete {
			return nil
		}
		// The next call with the same operation continues the cleanup.
		if receipt.State != memy.RevocationCommitted {
			return fmt.Errorf("cleanup stopped in state %s: %w", receipt.State, errUnexpected)
		}
	}
}

// absent confirms that a record is not readable.
func (d desk[P, R]) absent(ctx context.Context, id string) error {
	_, err := d.get(ctx, id)
	if errors.Is(err, memy.ErrNotFound) {
		return nil
	}
	return fmt.Errorf("record %s must be absent: %w", id, errors.Join(errUnexpected, err))
}
