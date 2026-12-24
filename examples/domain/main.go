// Command domain gives types their own versions and corrects one fact under two
// policies. It needs neither SQLite nor a network.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/store/memory"
)

const (
	operator         EmployeeID = 57
	replyDelay       Claim      = "reply-delay"
	firstTicket      TicketID   = 101
	laterTicket      TicketID   = 102
	firstMinutes                = 15
	laterMinutes                = 20
	wholeMinutes                = 120
	importedHours               = 2
	sourceRevision              = "1"
	minutesNamespace            = "delay-minutes"
	hoursNamespace              = "delay-hours"
)

// Every meaning of the delay lives in a scope of its own.
func scopeOf(namespace string) memy.Scope {
	return memy.Scope{Tenant: "acme", Namespace: namespace, Subject: "desk"}
}

func main() {
	store := memory.New()
	err := errors.Join(run(context.Background(), store, os.Stdout), store.Close())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, store memy.Store, out io.Writer) error {
	for _, step := range []func(context.Context, memy.Store, io.Writer) error{
		showReview, showVersions, showImport, showPolicies,
	} {
		if err := step(ctx, store, out); err != nil {
			return err
		}
	}
	return nil
}

func ticket(number TicketID) memy.Source[Ticket] {
	return memy.Source[Ticket]{
		ID:        "ticket-" + strconv.FormatInt(int64(number), 10),
		Revision:  sourceRevision,
		Reference: Ticket{ID: number},
	}
}

func delayNote(minutes int64, source memy.Source[Ticket]) memy.Suggestion[Delay, Ticket] {
	return memy.Suggestion[Delay, Ticket]{
		Payload:   Delay{Minutes: minutes},
		Sources:   []memy.Source[Ticket]{source},
		Evidence:  "the customer asked for this delay",
		Extractor: "manual/v1",
	}
}

func openMinutes(store memy.Store, scope memy.Scope) (desk[Delay, Ticket], error) {
	d, err := newDesk(store, scope, minutesCodec{}, ticketCodec{})
	if err != nil {
		return d, err
	}
	return d, errors.Join(d.sources.Put(scope, ticket(firstTicket)), d.sources.Put(scope, ticket(laterTicket)))
}

// showReview separates a proposal, a decision and a record.
func showReview(ctx context.Context, store memy.Store, out io.Writer) error {
	d, err := openMinutes(store, scopeOf(minutesNamespace))
	if err != nil {
		return err
	}
	p, err := d.remember(ctx, "first", delayNote(firstMinutes, ticket(firstTicket)))
	if err != nil {
		return err
	}
	target := firstRecord(p)
	if err = d.absent(ctx, target.RecordID); err != nil {
		return err
	}
	acceptance, err := d.engine.Accept(ctx, d.who, d.scope, p.ID, p.Digest, p.Revision, d.purpose)
	if err != nil {
		return err
	}
	if err = d.absent(ctx, target.RecordID); err != nil {
		return err
	}
	fmt.Fprintln(out, "After Remember and Accept: no canonical record.")
	receipt, err := d.engine.Commit(ctx, d.who, d.scope, acceptance.Purpose, memy.CommitRequest{
		OperationID: "commit-first", ProposalID: p.ID, Acceptance: acceptance,
		RecordID: target.RecordID, Expected: target.Expected, Reconcile: target.Reconcile,
	})
	if err != nil {
		return err
	}
	record, err := d.get(ctx, receipt.RecordID)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "First Commit: revision %d, %d minutes, ticket %d.\n",
		record.Revision, record.Payload.Minutes, record.Provenance.Sources[0].Reference.ID)
	return nil
}

// showVersions opens the scope of minutes with the codec of hours.
func showVersions(ctx context.Context, store memy.Store, out io.Writer) error {
	minutes, err := openMinutes(store, scopeOf(minutesNamespace))
	if err != nil {
		return err
	}
	receipt, err := minutes.record(ctx, "whole", delayNote(wholeMinutes, ticket(firstTicket)))
	if err != nil {
		return err
	}
	hours, err := newDesk(store, scopeOf(minutesNamespace), hoursCodec{}, ticketCodec{})
	if err != nil {
		return err
	}
	if _, err = hours.get(ctx, receipt.RecordID); !errors.Is(err, memy.ErrSchema) {
		return fmt.Errorf("minutes were read as hours: %w", errors.Join(errUnexpected, err))
	}
	fmt.Fprintln(out, "Hours codec on minutes: refused.")
	return nil
}

func showImport(ctx context.Context, store memy.Store, out io.Writer) error {
	minutes, err := openMinutes(store, scopeOf(minutesNamespace))
	if err != nil {
		return err
	}
	// The same operations return the saved receipts and add no records.
	short, err := minutes.record(ctx, "first", delayNote(firstMinutes, ticket(firstTicket)))
	if err != nil {
		return err
	}
	whole, err := minutes.record(ctx, "whole", delayNote(wholeMinutes, ticket(firstTicket)))
	if err != nil {
		return err
	}
	hours, err := newDesk(store, scopeOf(hoursNamespace), hoursCodec{}, ticketCodec{})
	if err != nil {
		return err
	}
	if err = hours.sources.Put(scopeOf(hoursNamespace), ticket(firstTicket)); err != nil {
		return err
	}
	if _, err = importHours(ctx, minutes, hours, short.RecordID); !errors.Is(err, errInexact) {
		return fmt.Errorf("an inexact import passed: %w", errors.Join(errUnexpected, err))
	}
	proposal, err := importHours(ctx, minutes, hours, whole.RecordID)
	if err != nil {
		return err
	}
	receipt, err := hours.approve(ctx, "approve-import", proposal, firstRecord(proposal))
	if err != nil {
		return err
	}
	record, err := hours.get(ctx, receipt.RecordID)
	if err != nil {
		return err
	}
	if record.Payload.Hours != importedHours {
		return errUnexpected
	}
	fmt.Fprintf(out, "Import: %d minutes became %d hours; %d minutes were refused.\n",
		wholeMinutes, record.Payload.Hours, firstMinutes)
	return nil
}

// showPolicies corrects the same claim in two scopes and withdraws the first ticket.
func showPolicies(ctx context.Context, store memy.Store, out io.Writer) error {
	same, sameID, err := correct(ctx, store, "same-history", policy(sameHistory))
	if err != nil {
		return err
	}
	if err = same.absent(ctx, sameID); err != nil {
		return err
	}
	fmt.Fprintf(out, "Same history: the correction left with source %d.\n", firstTicket)
	fresh, freshID, err := correct(ctx, store, "independent-claim", policy(independentClaim))
	if err != nil {
		return err
	}
	record, err := fresh.get(ctx, freshID)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Independent claim: %d minutes stayed readable.\n", record.Payload.Minutes)
	return nil
}

func correct(
	ctx context.Context, store memy.Store, namespace string, resolver memy.Resolver[Delay, Ticket, Claim],
) (desk[Delay, Ticket], string, error) {
	d, err := openMinutes(store, scopeOf(namespace))
	if err != nil {
		return d, "", err
	}
	first, err := d.record(ctx, "first", delayNote(firstMinutes, ticket(firstTicket)))
	if err != nil {
		return d, "", err
	}
	current, err := d.get(ctx, first.RecordID)
	if err != nil {
		return d, "", err
	}
	proposal, err := d.remember(ctx, "later", delayNote(laterMinutes, ticket(laterTicket)))
	if err != nil {
		return d, "", err
	}
	// Resolve once and keep the target: a retry must repeat the same decision.
	target, err := resolver.Resolve(ctx, replyDelay, proposal, []memy.Record[Delay, Ticket]{current})
	if err != nil {
		return d, "", err
	}
	receipt, err := d.approve(ctx, "commit-later", proposal, target)
	if err != nil {
		return d, "", err
	}
	return d, receipt.RecordID, d.forgetSource(ctx, "forget-first", ticket(firstTicket).ID)
}
