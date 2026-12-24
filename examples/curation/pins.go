package main

import (
	"context"
	"errors"
	"slices"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/examples/managed-projections/host"
	"github.com/skosovsky/memy/reference"
)

// pins is the application's own list of exact revisions of one scope. A pin is
// only a wish to show a fact first. It gives no rights and keeps no text.
type pins struct{ refs []memy.RevisionRef }

func (p *pins) add(ref memy.RevisionRef) {
	if !slices.Contains(p.refs, ref) {
		p.refs = append(p.refs, ref)
	}
}

// remove forgets the wish. The canonical fact stays.
func (p *pins) remove(ref memy.RevisionRef) {
	p.refs = slices.DeleteFunc(p.refs, func(r memy.RevisionRef) bool { return r == ref })
}

// replace is the explicit choice of a person after the question of a notice. The
// chosen revision may be pinned already, one place is enough for it.
func (p *pins) replace(old, chosen memy.RevisionRef) {
	i := slices.Index(p.refs, old)
	if i < 0 || old == chosen {
		return
	}
	if slices.Contains(p.refs, chosen) {
		p.remove(old)
		return
	}
	p.refs[i] = chosen
}

type pinState string

const (
	shown       pinState = "shown"
	omitted     pinState = "omitted"     // reason says why the budget left it out
	replaced    pinState = "replaced"    // ask whether newer should be pinned
	unavailable pinState = "unavailable" // no cause is given
)

// notice explains one pin to a person who may read this scope.
type notice struct {
	pin    memy.RevisionRef
	state  pinState
	reason string
	newer  memy.RevisionRef
}

// pinnedFirst keeps the order of the request: pins, then found facts.
type pinnedFirst struct{ order []memy.RevisionRef }

func (r pinnedFirst) Rank(
	ctx context.Context, records []memy.Ranked[Preference, string],
) ([]memy.Ranked[Preference, string], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	place := func(item memy.Ranked[Preference, string]) int {
		return slices.Index(r.order, memy.RevisionRef{RecordID: item.Record.ID, Revision: item.Record.Revision})
	}
	ordered := slices.Clone(records)
	slices.SortStableFunc(ordered, func(a, b memy.Ranked[Preference, string]) int { return place(a) - place(b) })
	for i := range ordered {
		ordered[i].Explanation = "pinned facts first, then the order of the search"
	}
	return ordered, nil
}

// deliver spends one budget on the whole JSON body with pinned and found facts.
// Every revision passes the same canonical checks. The fence is taken before
// reading, save needs it.
func (d desk) deliver(
	ctx context.Context, actor string, p *pins, found []memy.RevisionRef, limit uint64,
) (memy.EpochFence, delivery, []notice, error) {
	fence, err := d.engine.Fence(ctx, actor, d.scope, helping)
	if err != nil {
		return fence, delivery{}, nil, err
	}
	refs := slices.Clone(p.refs)
	for _, ref := range found {
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	result, err := memy.RecallProjected(ctx, d.engine, actor, d.scope, host.Query{Refs: refs}, host.Search{},
		pinnedFirst{refs}, memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: helping},
			Search: memy.SearchOptions{MaxCandidates: memy.MaxSearchCandidates}, Limit: memy.MaxSearchCandidates,
		},
		reference.ProjectorFunc[Preference, string, Preference]{
			PolicyVersion: "show-preference/v1",
			Apply:         func(ctx context.Context, r record) (Preference, error) { return r.Payload, ctx.Err() },
		},
		&memy.ProjectionBudget[Preference, string]{
			Max: limit, Codec: memy.JSONCodec[Preference]{}, Policy: reference.JSONPacking[Preference, string]{},
		})
	if err != nil {
		return fence, delivery{}, nil, err
	}
	notices := make([]notice, 0, len(p.refs))
	for _, pin := range p.refs {
		n, err := d.explain(ctx, actor, pin, result)
		if err != nil {
			return fence, delivery{}, nil, err
		}
		notices = append(notices, n)
	}
	return fence, result, notices, nil
}

func (d desk) explain(ctx context.Context, actor string, pin memy.RevisionRef, result delivery) (notice, error) {
	for _, p := range result.Projections {
		if p.RecordID == pin.RecordID && p.Revision == pin.Revision {
			return notice{pin: pin, state: shown}, nil
		}
	}
	for _, o := range result.Omissions {
		if o.Ref == pin {
			return notice{pin: pin, state: omitted, reason: o.Reason}, nil
		}
	}
	current, err := d.engine.Get(ctx, actor, d.scope, pin.RecordID, memy.ReadOptions{Purpose: helping})
	if hidden(err) {
		return notice{pin: pin, state: unavailable}, nil // withdrawn, or a summary of corrected facts
	}
	if err != nil {
		return notice{}, err
	}
	if current.Revision <= pin.Revision {
		return notice{pin: pin, state: unavailable}, nil // nothing newer to offer
	}
	return notice{
		pin: pin, state: replaced, newer: memy.RevisionRef{RecordID: current.ID, Revision: current.Revision},
	}, nil
}

// hidden is true when the memory refuses the fact itself. The engine joins its
// verdict with the cause, so every cause must be a known one: a failed read is a
// failure of the delivery and says nothing about the fact.
func hidden(err error) bool {
	//nolint:errorlint // the tree is walked to look at every cause, not at the first match
	switch wrapped := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		return !slices.ContainsFunc(wrapped.Unwrap(), func(cause error) bool { return !hidden(cause) })
	case interface{ Unwrap() error }:
		return hidden(wrapped.Unwrap())
	}
	return errors.Is(err, memy.ErrNotFound) || errors.Is(err, memy.ErrStaleInput) || errors.Is(err, memy.ErrRevoked)
}

// save keeps the exact delivered bytes with every shown and omitted revision.
func (d desk) save(ctx context.Context, fence memy.EpochFence, handle string, result delivery) (string, error) {
	body, err := envelope.PrepareJSON(fence.Scope, result, maxBody)
	if err != nil {
		return "", err
	}
	var key string
	err = d.engine.WithDerivedWrite(ctx, owner, fence, helping, body.Lineage, func(ctx context.Context) error {
		var writeErr error
		key, writeErr = d.copies.Put(ctx, fence, checkpoint.Artifact{
			Scope: fence.Scope, Handle: handle, Lineage: body.Lineage, Data: body.Data,
		})
		return writeErr
	})
	return key, err
}

func (d desk) saved(ctx context.Context, key string) (checkpoint.Delivery[delivery], error) {
	return checkpoint.ReadValidated(ctx, d.copies, d.engine, owner, d.scope, helping, key,
		func(scope memy.Scope, lineage []memy.RevisionRef, data []byte) (delivery, error) {
			return envelope.ValidateJSON[Preference, string](scope, lineage, data, maxBody)
		})
}
