package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

const resolverVersion = "delay-corrections/v1"

var (
	errDependent  = errors.New("the fact depends on another record or its source")
	errUnexpected = errors.New("unexpected state")
)

// policy is a memy.Resolver with the claim key of this application.
type policy = reference.ResolverFunc[Delay, Ticket, Claim]

// firstRecord gives a new fact its own record ID.
func firstRecord[P, R any](p memy.Proposal[P, R]) memy.CommitTarget {
	return memy.CommitTarget{
		RecordID: p.ID,
		Reconcile: memy.Reconciliation{
			Mode: memy.Append, PolicyVersion: resolverVersion, Basis: "nothing to correct",
		},
	}
}

// sameHistory writes the correction as the next revision of the same record.
// Withdrawing any source of that record removes the correction too.
func sameHistory(
	_ context.Context, claim Claim, _ memy.Proposal[Delay, Ticket], current []memy.Record[Delay, Ticket],
) (memy.CommitTarget, error) {
	if len(current) != 1 {
		return memy.CommitTarget{}, fmt.Errorf("%s has %d records: %w", claim, len(current), memy.ErrConflict)
	}
	return supersede(claim, current[0].ID, current[0].Revision, current[0]), nil
}

// independentClaim gives the correction its own record. Related only marks the
// old revision as superseded. The correction then survives the withdrawal of
// the old source, so the policy refuses a fact that depends on it. The engine
// cannot detect a dependency that the application did not declare.
func independentClaim(
	_ context.Context, claim Claim, p memy.Proposal[Delay, Ticket], current []memy.Record[Delay, Ticket],
) (memy.CommitTarget, error) {
	if len(current) != 1 {
		return memy.CommitTarget{}, fmt.Errorf("%s has %d records: %w", claim, len(current), memy.ErrConflict)
	}
	if len(p.Suggestion.Lineage) != 0 {
		return memy.CommitTarget{}, errDependent
	}
	for _, source := range p.Suggestion.Sources {
		for _, old := range current[0].Provenance.Sources {
			if source.ID == old.ID {
				return memy.CommitTarget{}, errDependent
			}
		}
	}
	return supersede(claim, p.ID, 0, current[0]), nil
}

func supersede(claim Claim, id string, expected memy.Version, old memy.Record[Delay, Ticket]) memy.CommitTarget {
	return memy.CommitTarget{
		RecordID: id,
		Expected: expected,
		Reconcile: memy.Reconciliation{
			Mode:          memy.Supersede,
			Related:       []memy.RevisionRef{{RecordID: old.ID, Revision: old.Revision}},
			PolicyVersion: resolverVersion,
			Basis:         "a later ticket corrects " + string(claim),
		},
	}
}
