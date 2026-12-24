package main

import (
	"context"
	"errors"

	"github.com/skosovsky/memy"
)

const minutesPerHour = 60

var (
	errInexact   = errors.New("the delay is not a whole number of hours")
	errCorrected = errors.New("the record has earlier revisions")
)

// importHours proposes a record of the minutes scope for the hours scope. It
// converts the value and never relabels stored bytes. The application reviews
// the proposal and commits it. The old record stays until its own withdrawal.
func importHours(
	ctx context.Context, from desk[Delay, Ticket], to desk[HourDelay, Ticket], id string,
) (memy.Proposal[HourDelay, Ticket], error) {
	old, err := from.get(ctx, id)
	if err != nil {
		return memy.Proposal[HourDelay, Ticket]{}, err
	}
	// A withdrawal of any earlier source removes the whole history, but the
	// current revision names only its own sources. A copy would lose the others.
	if old.Revision != 1 {
		return memy.Proposal[HourDelay, Ticket]{}, errCorrected
	}
	// Lineage points inside one scope. Import the inputs first and rebuild it.
	if len(old.Provenance.Lineage) != 0 {
		return memy.Proposal[HourDelay, Ticket]{}, errDependent
	}
	if old.Payload.Minutes%minutesPerHour != 0 {
		return memy.Proposal[HourDelay, Ticket]{}, errInexact
	}
	return to.remember(ctx, "import-"+old.ID, memy.Suggestion[HourDelay, Ticket]{
		Payload:       HourDelay{Hours: old.Payload.Minutes / minutesPerHour},
		Sources:       old.Provenance.Sources,
		Evidence:      old.Provenance.Evidence,
		Extractor:     "minutes-to-hours/v1",
		ObservedAt:    old.ObservedAt,
		Valid:         old.Valid,
		ExpiresAt:     old.ExpiresAt,
		Losses:        old.Provenance.Losses,
		Uncertainties: old.Provenance.Uncertainties,
	})
}
