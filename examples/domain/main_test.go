package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/conformance"
	"github.com/skosovsky/memy/store/memory"
	"github.com/skosovsky/memy/store/sqlite"
)

// queue gives the same reference bytes another meaning.
type queue struct {
	Number int64 `json:"ticket"`
}

type queueCodec struct{ memy.JSONCodec[queue] }

func (queueCodec) Version() string { return "support-queue/v1" }

// counted records whether the engine asked the codec to read stored bytes.
type counted[T any] struct {
	memy.Codec[T]

	decoded *int
}

func (c counted[T]) Decode(raw []byte) (T, error) {
	*c.decoded++
	return c.Codec.Decode(raw)
}

func eachStore(t *testing.T, run func(*testing.T, memy.Store)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { run(t, closing(t, memory.New())) })
	t.Run("sqlite", func(t *testing.T) {
		store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "memory.db"), sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		run(t, closing(t, store))
	})
}

func closing(t *testing.T, store memy.Store) memy.Store {
	t.Helper()
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

// register makes the sources of a record known to another desk of the scope.
func register[P, R any](t *testing.T, d desk[P, R], reference R) {
	t.Helper()
	if err := d.sources.Put(
		d.scope,
		memy.Source[R]{ID: "ticket-101", Revision: "1", Reference: reference},
	); err != nil {
		t.Fatal(err)
	}
}

func openDesk[P, R any](
	t *testing.T, store memy.Store, payload memy.Codec[P], reference memy.Codec[R],
) desk[P, R] {
	t.Helper()
	d, err := newDesk(store, scopeOf(minutesNamespace), payload, reference)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// recorded opens the minutes desk and commits 15 minutes for ticket 101.
func recorded(t *testing.T, store memy.Store) (desk[Delay, Ticket], memy.CommitReceipt) {
	t.Helper()
	d := openDesk(t, store, minutesCodec{}, ticketCodec{})
	receipt, err := d.record(t.Context(), "first", delayNote(15, ticketSource(t, d, 101)))
	if err != nil {
		t.Fatal(err)
	}
	return d, receipt
}

func ticketSource(t *testing.T, d desk[Delay, Ticket], number TicketID) memy.Source[Ticket] {
	t.Helper()
	source := ticket(number)
	if err := d.sources.Put(d.scope, source); err != nil {
		t.Fatal(err)
	}
	return source
}

func TestExample(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		var out bytes.Buffer
		// Act.
		err := run(t.Context(), store, &out)
		// Assert.
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{
			"After Remember and Accept: no canonical record.",
			"First Commit: revision 1, 15 minutes, ticket 101.",
			"Hours codec on minutes: refused.",
			"Import: 120 minutes became 2 hours; 15 minutes were refused.",
			"Same history: the correction left with source 101.",
			"Independent claim: 20 minutes stayed readable.",
		} {
			if !strings.Contains(out.String(), line) {
				t.Errorf("missing %q in\n%s", line, out.String())
			}
		}
	})
}

func TestDomainVersion(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange: 15 minutes, both types under their own versions.
		d, receipt := recorded(t, store)
		var payloads, references int
		hours := openDesk(t, store, counted[HourDelay]{hoursCodec{}, &payloads}, ticketCodec{})
		queues := openDesk(t, store, minutesCodec{}, counted[queue]{queueCodec{}, &references})
		register(t, hours, Ticket{ID: 101})
		register(t, queues, queue{Number: 101})
		payloads, references = 0, 0
		// Act.
		_, payloadErr := hours.get(t.Context(), receipt.RecordID)
		_, referenceErr := queues.get(t.Context(), receipt.RecordID)
		after, err := d.get(t.Context(), receipt.RecordID)
		// Assert: refused before the bytes were read with another meaning.
		if !errors.Is(payloadErr, memy.ErrSchema) || !errors.Is(referenceErr, memy.ErrSchema) ||
			payloads != 0 || references != 0 {
			t.Fatalf("payload=%v (%d) reference=%v (%d)", payloadErr, payloads, referenceErr, references)
		}
		if err != nil || after.Payload.Minutes != 15 || after.Revision != 1 ||
			after.Provenance.Sources[0].Reference.ID != 101 {
			t.Fatalf("record: %+v %v", after, err)
		}
	})
}

// TestStockCodecRisk is a diagnostic control, not a recommendation. The stock
// codec has one version for every type, so 15 minutes are read as 15 hours.
func TestStockCodecRisk(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		d := openDesk(t, store, memy.JSONCodec[Delay]{}, memy.JSONCodec[Ticket]{})
		receipt, err := d.record(t.Context(), "first", delayNote(15, ticketSource(t, d, 101)))
		if err != nil {
			t.Fatal(err)
		}
		wrongUnit := openDesk(t, store, memy.JSONCodec[HourDelay]{}, memy.JSONCodec[Ticket]{})
		register(t, wrongUnit, Ticket{ID: 101})
		wrongReference := openDesk(t, store, memy.JSONCodec[Delay]{}, memy.JSONCodec[queue]{})
		register(t, wrongReference, queue{Number: 101})
		// Act.
		hours, hoursErr := wrongUnit.get(t.Context(), receipt.RecordID)
		other, otherErr := wrongReference.get(t.Context(), receipt.RecordID)
		// Assert.
		if hoursErr != nil || hours.Payload.Hours != 15 {
			t.Fatalf("payload: %+v %v", hours, hoursErr)
		}
		if otherErr != nil || other.Provenance.Sources[0].Reference.Number != 101 {
			t.Fatalf("reference: %+v %v", other, otherErr)
		}
	})
}

// TestCodecContract passes for the codec of minutes, the codec of hours and the
// stock one. Each suite sees one codec and its own samples. It checks the byte
// form and cannot know what the number means.
func TestCodecContract(t *testing.T) {
	malformed := [][]byte{[]byte("{"), []byte(`{"delay":1,"delay":2}`), []byte(`{"delay":"15"}`), []byte(`{"wait":15}`)}
	for name, codec := range map[string]memy.Codec[HourDelay]{"own": hoursCodec{}, "stock": memy.JSONCodec[HourDelay]{}} {
		t.Run("hours/"+name, func(t *testing.T) { codecContract(t, codec, HourDelay{Hours: 15}, malformed) })
	}
	t.Run("minutes", func(t *testing.T) { codecContract(t, minutesCodec{}, Delay{Minutes: 15}, malformed) })
	malformed = [][]byte{
		[]byte("{"), []byte(`{"ticket":1,"ticket":2}`), []byte(`{"ticket":"101"}`), []byte(`{"queue":101}`),
	}
	t.Run("ticket", func(t *testing.T) { codecContract(t, ticketCodec{}, Ticket{ID: 101}, malformed) })
	t.Run("queue", func(t *testing.T) { codecContract(t, queueCodec{}, queue{Number: 101}, malformed) })
}

func codecContract[T comparable](t *testing.T, codec memy.Codec[T], sample T, malformed [][]byte) {
	t.Helper()
	conformance.CodecSuite(t, codec, []T{sample}, func(a, b T) bool { return a == b }, malformed)
	for _, raw := range malformed {
		if value, err := codec.Decode(raw); !errors.Is(err, memy.ErrInvalid) {
			t.Fatalf("%s: %+v %v", raw, value, err)
		}
	}
}

// detailedNote sets every property that an import must keep.
func detailedNote(source memy.Source[Ticket]) memy.Suggestion[Delay, Ticket] {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	note := delayNote(120, source)
	note.ObservedAt = day
	note.Valid = memy.Interval{Known: true, From: day, To: day.AddDate(1, 0, 0)}
	note.ExpiresAt = day.AddDate(0, 6, 0)
	note.Losses = []string{"rounded by the customer"}
	note.Uncertainties = []string{"weekends are not mentioned"}
	return note
}

func requireImported(t *testing.T, target memy.Record[HourDelay, Ticket], source memy.Record[Delay, Ticket]) {
	t.Helper()
	if target.Payload.Hours != 2 || target.Revision != 1 {
		t.Fatalf("target: %+v", target)
	}
	note := detailedNote(ticket(101))
	wanted := memy.Provenance[Ticket]{
		Sources: note.Sources, Extractor: "minutes-to-hours/v1", Evidence: note.Evidence,
		Lineage: source.Provenance.Lineage, Losses: note.Losses, Uncertainties: note.Uncertainties,
	}
	if !reflect.DeepEqual(target.Provenance, wanted) || !target.ObservedAt.Equal(note.ObservedAt) ||
		target.Valid != note.Valid || !target.ExpiresAt.Equal(note.ExpiresAt) {
		t.Fatalf("provenance: %+v, want %+v", target, wanted)
	}
}

func TestImportHours(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		minutes := openDesk(t, store, minutesCodec{}, ticketCodec{})
		note := detailedNote(ticketSource(t, minutes, 101))
		old, err := minutes.record(t.Context(), "first", note)
		if err != nil {
			t.Fatal(err)
		}
		hours, err := newDesk(store, scopeOf(hoursNamespace), hoursCodec{}, ticketCodec{})
		if err != nil {
			t.Fatal(err)
		}
		// Act: the first call comes before the host registered the source.
		_, unknown := importHours(t.Context(), minutes, hours, old.RecordID)
		if err = hours.sources.Put(hours.scope, ticket(101)); err != nil {
			t.Fatal(err)
		}
		proposal, err := importHours(t.Context(), minutes, hours, old.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		_, unreviewed := hours.get(t.Context(), proposal.ID)
		receipt, err := hours.approve(t.Context(), "approve-import", proposal, firstRecord(proposal))
		if err != nil {
			t.Fatal(err)
		}
		source, sourceErr := minutes.get(t.Context(), old.RecordID)
		target, targetErr := hours.get(t.Context(), receipt.RecordID)
		// Assert.
		if !errors.Is(unknown, memy.ErrSourceUnavailable) || !errors.Is(unreviewed, memy.ErrNotFound) {
			t.Fatalf("unknown source=%v before review=%v", unknown, unreviewed)
		}
		if sourceErr != nil || source.Payload.Minutes != 120 || source.Revision != 1 {
			t.Fatalf("source: %+v %v", source, sourceErr)
		}
		if targetErr != nil {
			t.Fatal(targetErr)
		}
		requireImported(t, target, source)
		requireTwoWithdrawals(t, minutes, hours, old.RecordID, receipt.RecordID)
	})
}

// requireTwoWithdrawals shows that scopes are independent: each needs its own Forget.
func requireTwoWithdrawals(
	t *testing.T, minutes desk[Delay, Ticket], hours desk[HourDelay, Ticket], oldID, newID string,
) {
	t.Helper()
	if err := minutes.forgetSource(t.Context(), "forget", "ticket-101"); err != nil {
		t.Fatal(err)
	}
	_, oldErr := minutes.get(t.Context(), oldID)
	_, kept := hours.get(t.Context(), newID)
	if err := hours.forgetSource(t.Context(), "forget", "ticket-101"); err != nil {
		t.Fatal(err)
	}
	_, gone := hours.get(t.Context(), newID)
	if !errors.Is(oldErr, memy.ErrNotFound) || kept != nil || !errors.Is(gone, memy.ErrNotFound) {
		t.Fatalf("old=%v before own withdrawal=%v after=%v", oldErr, kept, gone)
	}
}

func TestImportRefusals(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange: 15 minutes are not whole hours, the second record is derived.
		minutes, first := recorded(t, store)
		derived := delayNote(120, ticketSource(t, minutes, 102))
		derived.Lineage = []memy.RevisionRef{{RecordID: first.RecordID, Revision: first.Revision}}
		second, err := minutes.record(t.Context(), "second", derived)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		hours, err := newDesk(store, scopeOf(hoursNamespace),
			memy.Codec[HourDelay](encoded[HourDelay]{hoursCodec{}, &calls}), ticketCodec{})
		if err != nil {
			t.Fatal(err)
		}
		for _, number := range []TicketID{101, 102} {
			if err = hours.sources.Put(hours.scope, ticket(number)); err != nil {
				t.Fatal(err)
			}
		}
		// Act.
		_, inexact := importHours(t.Context(), minutes, hours, first.RecordID)
		_, dependent := importHours(t.Context(), minutes, hours, second.RecordID)
		_, missing := importHours(t.Context(), minutes, hours, "absent")
		_, corrected := importHours(t.Context(), minutes, hours, correctedOnce(t, minutes))
		// Assert: nothing was even encoded for the new scope.
		if !errors.Is(inexact, errInexact) || !errors.Is(dependent, errDependent) ||
			!errors.Is(missing, memy.ErrNotFound) || !errors.Is(corrected, errCorrected) || calls != 0 {
			t.Fatalf("inexact=%v dependent=%v missing=%v corrected=%v encoded=%d",
				inexact, dependent, missing, corrected, calls)
		}
	})
}

// correctedOnce writes 60 minutes from ticket 101 and corrects them to 120 from
// ticket 102 under the same record ID.
func correctedOnce(t *testing.T, d desk[Delay, Ticket]) string {
	t.Helper()
	first, err := d.record(t.Context(), "history", delayNote(60, ticket(101)))
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.get(t.Context(), first.RecordID)
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := d.remember(t.Context(), "history-correction", delayNote(120, ticket(102)))
	if err != nil {
		t.Fatal(err)
	}
	target, err := policy(sameHistory).
		Resolve(t.Context(), replyDelay, proposal, []memy.Record[Delay, Ticket]{current})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := d.approve(t.Context(), "approve-correction", proposal, target)
	if err != nil || receipt.RecordID != first.RecordID || receipt.Revision != 2 {
		t.Fatalf("correction: %+v %v", receipt, err)
	}
	return receipt.RecordID
}

type encoded[T any] struct {
	memy.Codec[T]

	calls *int
}

func (c encoded[T]) Encode(value T) ([]byte, error) {
	*c.calls++
	return c.Codec.Encode(value)
}

func TestCorrectionPolicies(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		d, first := recorded(t, store)
		current, err := d.get(t.Context(), first.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		records := []memy.Record[Delay, Ticket]{current}
		ref := memy.RevisionRef{RecordID: first.RecordID, Revision: 1}
		independent, err := d.remember(t.Context(), "independent", delayNote(20, ticketSource(t, d, 102)))
		if err != nil {
			t.Fatal(err)
		}
		shared, err := d.remember(t.Context(), "shared", delayNote(20, ticket(101)))
		if err != nil {
			t.Fatal(err)
		}
		note := delayNote(20, ticket(102))
		note.Lineage = []memy.RevisionRef{ref}
		derived, err := d.remember(t.Context(), "derived", note)
		if err != nil {
			t.Fatal(err)
		}
		// Act.
		same, sameErr := policy(sameHistory).Resolve(t.Context(), replyDelay, independent, records)
		fresh, freshErr := policy(independentClaim).Resolve(t.Context(), replyDelay, independent, records)
		_, sharedErr := policy(independentClaim).Resolve(t.Context(), replyDelay, shared, records)
		_, derivedErr := policy(independentClaim).Resolve(t.Context(), replyDelay, derived, records)
		_, sameEmpty := policy(sameHistory).Resolve(t.Context(), replyDelay, independent, nil)
		_, freshEmpty := policy(independentClaim).Resolve(t.Context(), replyDelay, independent, nil)
		after, afterErr := d.get(t.Context(), first.RecordID)
		// Assert.
		if sameErr != nil || same.RecordID != first.RecordID || same.Expected != 1 ||
			same.Reconcile.Mode != memy.Supersede || len(same.Reconcile.Related) != 1 || same.Reconcile.Related[0] != ref {
			t.Fatalf("same history: %+v %v", same, sameErr)
		}
		if freshErr != nil || fresh.RecordID == first.RecordID || fresh.Expected != 0 ||
			fresh.Reconcile.Mode != memy.Supersede || len(fresh.Reconcile.Related) != 1 ||
			fresh.Reconcile.Related[0] != ref {
			t.Fatalf("independent claim: %+v %v", fresh, freshErr)
		}
		if !errors.Is(sharedErr, errDependent) || !errors.Is(derivedErr, errDependent) ||
			!errors.Is(sameEmpty, memy.ErrConflict) || !errors.Is(freshEmpty, memy.ErrConflict) {
			t.Fatalf("shared=%v derived=%v empty=%v %v", sharedErr, derivedErr, sameEmpty, freshEmpty)
		}
		if afterErr != nil || after.State != memy.Active || after.Revision != 1 {
			t.Fatalf("a refused decision changed the record: %+v %v", after, afterErr)
		}
	})
}

// TestForgetSourceFinishesCleanup withdraws more records than one call cleans.
func TestForgetSourceFinishesCleanup(t *testing.T) {
	eachStore(t, func(t *testing.T, store memy.Store) {
		// Arrange.
		d := openDesk(t, store, minutesCodec{}, ticketCodec{})
		source := ticketSource(t, d, 101)
		ids := make([]string, 0, 5)
		for _, operation := range []string{"one", "two", "three", "four", "five"} {
			receipt, err := d.record(t.Context(), operation, delayNote(15, source))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, receipt.RecordID)
		}
		// Act.
		err := d.forgetSource(t.Context(), "forget", source.ID)
		_, next := d.record(t.Context(), "next", delayNote(20, ticketSource(t, d, 102)))
		// Assert: an unfinished cleanup would keep the scope closed.
		if err != nil || next != nil {
			t.Fatalf("forget=%v next=%v", err, next)
		}
		for _, id := range ids {
			if err = d.absent(t.Context(), id); err != nil {
				t.Error(err)
			}
		}
	})
}

// TestIndependentClaimComparesEverySource looks past the first source and past
// the source revision: a new revision of a ticket is still the same ticket.
func TestIndependentClaimComparesEverySource(t *testing.T) {
	// Arrange.
	revised := ticket(101)
	revised.Revision = "2"
	old := memy.Record[Delay, Ticket]{ID: "old", Revision: 1}
	old.Provenance.Sources = []memy.Source[Ticket]{ticket(100), ticket(101)}
	for name, tc := range map[string]struct {
		sources []memy.Source[Ticket]
		want    error
	}{
		"second source": {[]memy.Source[Ticket]{ticket(102), ticket(101)}, errDependent},
		"new revision":  {[]memy.Source[Ticket]{revised}, errDependent},
		"none shared":   {[]memy.Source[Ticket]{ticket(102), ticket(103)}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			proposal := memy.Proposal[Delay, Ticket]{ID: "new"}
			proposal.Suggestion.Sources = tc.sources
			// Act.
			target, err := policy(independentClaim).
				Resolve(t.Context(), replyDelay, proposal, []memy.Record[Delay, Ticket]{old})
			// Assert.
			if !errors.Is(err, tc.want) || (err == nil) != (target.RecordID == "new") {
				t.Fatalf("%+v %v", target, err)
			}
		})
	}
}

func TestDeskAuthority(t *testing.T) {
	// Arrange.
	d, receipt := recorded(t, closing(t, memory.New()))
	stranger, marketing := d, d
	stranger.who = Employee{ID: 58}
	marketing.purpose = "marketing"
	// Act.
	_, strangerErr := stranger.get(t.Context(), receipt.RecordID)
	_, purposeErr := marketing.get(t.Context(), receipt.RecordID)
	// Assert.
	if !errors.Is(strangerErr, memy.ErrUnauthorized) || !errors.Is(purposeErr, memy.ErrUnauthorized) {
		t.Fatalf("stranger=%v purpose=%v", strangerErr, purposeErr)
	}
}
