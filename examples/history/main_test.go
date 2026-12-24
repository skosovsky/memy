package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
	"github.com/skosovsky/memy/store/sqlite"
)

func november() time.Time { return on("2026-11-15") }

func eachStore(t *testing.T, run func(*testing.T, host)) {
	t.Helper()
	eachPause(t, func(t *testing.T, h host, _ *pause) { run(t, h) })
}

// pause runs a change right before the chosen write transaction of the store.
type pause struct {
	memy.Store

	left   int
	change func()
}

func (p *pause) Update(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	if p.left > 0 {
		p.left--
		if p.left == 0 {
			p.change()
		}
	}
	return p.Store.Update(ctx, scope, fn)
}

func eachPause(t *testing.T, run func(*testing.T, host, *pause)) {
	t.Helper()
	open := func(t *testing.T, store memy.Store) {
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		})
		p := &pause{Store: store}
		h, err := newHost(p)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.story(t.Context()); err != nil {
			t.Fatal(err)
		}
		run(t, h, p)
	}
	t.Run("memory", func(t *testing.T) { open(t, memory.New()) })
	t.Run("sqlite", func(t *testing.T) {
		store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "memory.db"), sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		open(t, store)
	})
}

// expect reads the state and compares the revision. Zero means no answer.
func (h host) expect(t *testing.T, period, known time.Time, want memy.Version, failure error) {
	t.Helper()
	r, err := h.read(t.Context(), period, known)
	if !errors.Is(err, failure) || r.Revision != want {
		t.Fatalf("known on %s: revision %d, want %d, error %v", known, r.Revision, want, err)
	}
	if want != 0 {
		source := r.Provenance.Sources[0]
		if r.ID != rentRecord || source != snapshot([]string{"v1", "v2"}[want-1]) ||
			h.sources.Validate(t.Context(), h.scope, source) != nil {
			t.Fatalf("record %+v", r)
		}
	}
}

func TestTwoDates(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		never := time.Time{}
		for _, c := range []struct {
			name          string
			period, known time.Time
			want          memy.Version
		}{
			{"before the first text", november(), on("2026-11-30"), 0},
			{"between the texts", november(), on("2026-12-02"), 1},
			{"after the correction", november(), on("2026-12-05"), 2},
			{"now", november(), never, 2},
			{"exactly at the correction", november(), on("2026-12-04"), 2},
			{"another month", on("2026-12-02"), on("2026-12-05"), 0},
			{"the end is not included", on("2026-12-01"), never, 0},
			{"the start is included", on("2026-11-01"), never, 2},
		} {
			t.Run(c.name, func(t *testing.T) {
				// Act and assert.
				var failure error
				if c.want == 0 {
					failure = memy.ErrNotFound
				}
				h.expect(t, c.period, c.known, c.want, failure)
			})
		}
	})
}

func TestSnapshotContinuesAfterEmptyPage(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange: one revision per page, the first one is already superseded.
		options := memy.SnapshotOptions{
			Read: dates(november(), on("2026-12-05")), Limit: 1, MaxBytes: 1 << 20,
		}
		var pages []int
		var last record
		// Act.
		for {
			page, err := h.engine.Snapshot(t.Context(), accountant, h.scope, options)
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, len(page.Records))
			if len(page.Records) != 0 {
				last = page.Records[0]
			}
			if page.Complete {
				break
			}
			options.Cursor = page.Cursor
		}
		// Assert: an empty page is not the end.
		if len(pages) != 2 || pages[0] != 0 || pages[1] != 1 || last.Revision != 2 {
			t.Fatalf("pages %v, last %+v", pages, last)
		}
	})
}

func TestHistoricalRecallNeedsTheRevision(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		known := on("2026-12-02")
		for _, step := range []struct {
			indexed memy.Version
			want    int
		}{{2, 0}, {1, 1}} {
			// Arrange.
			if err := h.put(t.Context(), step.indexed); err != nil {
				t.Fatal(err)
			}
			// Act.
			found, err := h.recall(t.Context(), november(), known)
			// Assert: the canonical store has the answer both times.
			if err != nil || len(found) != step.want || (step.want == 1 && found[0].Revision != 1) {
				t.Fatalf("%+v %v", found, err)
			}
			h.expect(t, november(), known, 1, nil)
		}
	})
}

func TestWithdrawnSourceClosesThePast(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		for _, revision := range []memy.Version{1, 2} {
			if err := h.put(t.Context(), revision); err != nil {
				t.Fatal(err)
			}
		}
		// Act.
		h.sources.Remove(h.scope, snapshot("v1").ID)
		if err := h.forget(t.Context(), snapshot("v1").ID); err != nil {
			t.Fatal(err)
		}
		// Assert: the index is clean and the old date does not bypass the withdrawal.
		raw, err := h.index.Search(t.Context(), h.scope, rentRecord, memy.SearchOptions{MaxCandidates: oneCall})
		if err != nil || len(raw.Candidates) != 0 {
			t.Fatalf("%+v %v", raw, err)
		}
		h.expect(t, november(), on("2026-12-02"), 0, memy.ErrNotFound)
		found, err := h.recall(t.Context(), november(), on("2026-12-02"))
		if err != nil || len(found) != 0 {
			t.Fatalf("%+v %v", found, err)
		}
		if all, err := h.versions(t.Context()); err == nil {
			t.Fatalf("versions %+v", all)
		}
	})
}

// TestChangeBetweenReads shows that two answers are not one snapshot.
func TestChangeBetweenReads(t *testing.T) {
	before, after := on("2026-12-02"), on("2026-12-05")
	t.Run("conflict", func(t *testing.T) {
		eachStore(t, func(t *testing.T, h host) {
			// Arrange.
			h.expect(t, november(), time.Time{}, 2, nil)
			// Act: another record disputes the current text.
			h.dispute(t)
			// Assert: the current state changed, the answers for the past did not.
			h.expect(t, november(), time.Time{}, 0, memy.ErrNotFound)
			h.expect(t, november(), after, 2, nil)
			all, err := h.versions(t.Context())
			if err != nil || len(all) != 2 || all[0].State != memy.Conflicted {
				t.Fatalf("the walk hides a conflict: %+v %v", all, err)
			}
		})
	})
	t.Run("rights", func(t *testing.T) {
		eachStore(t, func(t *testing.T, h host) {
			h.expect(t, november(), before, 1, nil)
			h.policy.Grant(accountant, h.scope, "rights/v2")
			h.expect(t, november(), after, 0, memy.ErrUnauthorized)
		})
	})
	t.Run("source revision", func(t *testing.T) {
		eachStore(t, func(t *testing.T, h host) {
			h.expect(t, november(), before, 1, nil)
			changed := snapshot("v1")
			changed.Revision = "2"
			if err := h.sources.Put(h.scope, changed); err != nil {
				t.Fatal(err)
			}
			// The same question has no answer now, the other version still has one.
			h.expect(t, november(), before, 0, memy.ErrStaleInput)
			h.expect(t, november(), after, 2, nil)
		})
	})
}

const disputeID = "explanation/rent-by-lawyer"

func (h host) dispute(t *testing.T) { h.other(t, disputeID, memy.Conflict) }

func (h host) replace(t *testing.T, id string) { h.other(t, id, memy.Supersede) }

// correctObjection replaces the objection by its own second revision.
func (h host) correctObjection(t *testing.T) {
	t.Helper()
	objection := memy.RevisionRef{RecordID: disputeID, Revision: 1}
	r, err := h.engine.Get(t.Context(), accountant, h.scope, objection.RecordID,
		memy.ReadOptions{Purpose: reading, IncludeConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	h.record(t, "corrected", memy.CommitRequest{
		RecordID: objection.RecordID, Expected: 1, Reconcile: memy.Reconciliation{
			Mode: memy.Supersede, PolicyVersion: "explanations/v1", Basis: "a letter",
			Related: []memy.RevisionRef{objection},
		},
	}, memy.Suggestion[Explanation, Report]{
		Payload: Explanation{"rent", "a softer opinion"}, Sources: r.Provenance.Sources,
		Evidence: "a letter", Extractor: "manual/v1", ObservedAt: h.clock.Now(), Valid: r.Valid,
	})
}

// another writes revision 3 of the text without the checks of publish.
func (h host) another(t *testing.T, mode memy.ReconcileMode, also ...memy.RevisionRef) {
	t.Helper()
	if mode != memy.Append {
		also = append(also, memy.RevisionRef{RecordID: rentRecord, Revision: 2})
	}
	h.revision(t, 2, mode, time.Time{}, also...)
}

func (h host) revision(
	t *testing.T, expected memy.Version, mode memy.ReconcileMode, expires time.Time, related ...memy.RevisionRef,
) {
	t.Helper()
	h.record(t, fmt.Sprintf("another-%d", expected), memy.CommitRequest{
		RecordID: rentRecord, Expected: expected, Reconcile: memy.Reconciliation{
			Mode: mode, PolicyVersion: "explanations/v1", Basis: "a letter", Related: related,
		},
	}, memy.Suggestion[Explanation, Report]{
		Payload: Explanation{"rent", "written by another program"}, Sources: []memy.Source[Report]{snapshot("v2")},
		Evidence: "a letter", Extractor: "manual/v1", ObservedAt: h.clock.Now(), ExpiresAt: expires,
		Valid: memy.Interval{Known: true, From: on("2026-11-01"), To: on("2026-12-01")},
	})
}

func (h host) record(
	t *testing.T, operation string, request memy.CommitRequest, s memy.Suggestion[Explanation, Report],
) {
	t.Helper()
	p, err := h.engine.Remember(t.Context(), accountant, h.scope, "remember-"+operation, reading, s)
	if err != nil {
		t.Fatal(err)
	}
	request.OperationID, request.ProposalID = "commit-"+operation, p.ID
	request.Acceptance, err = h.engine.Accept(t.Context(), accountant, h.scope, p.ID, p.Digest, p.Revision, reading)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.engine.Commit(t.Context(), accountant, h.scope, reading, request); err != nil {
		t.Fatal(err)
	}
}

// other writes a record with another ID. Append only adds a neighbour.
func (h host) other(t *testing.T, id string, mode memy.ReconcileMode) {
	t.Helper()
	source := memy.Source[Report]{ID: "letter/" + id, Revision: "1", Reference: Report{Name: id}}
	h.supply(t, source)
	current, err := h.read(t.Context(), november(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var related []memy.RevisionRef
	if mode != memy.Append {
		related = append(related, memy.RevisionRef{RecordID: rentRecord, Revision: current.Revision})
	}
	h.record(t, id, memy.CommitRequest{RecordID: id, Reconcile: memy.Reconciliation{
		Mode: mode, PolicyVersion: "explanations/v1", Basis: "a letter", Related: related,
	}}, memy.Suggestion[Explanation, Report]{
		Payload: Explanation{"rent", "another opinion"}, Sources: []memy.Source[Report]{source},
		Evidence: "a letter", Extractor: "manual/v1", ObservedAt: h.clock.Now(), Valid: current.Valid,
	})
}

func TestDraftAfterPause(t *testing.T) {
	third := func(expected memy.Version) draft {
		return newDraft("v3", "a refund is expected", expected, on("2026-12-10"))
	}
	for name, c := range map[string]struct {
		expected memy.Version
		change   func(host)
		want     error
		current  memy.Version
	}{
		"nothing changed":   {2, func(host) {}, nil, 3},
		"text was replaced": {1, func(host) {}, errAsk, 2},
		"rights were revoked": {
			2, func(h host) { h.policy.Grant(accountant, h.scope, "rights/v2", memy.ActionRead) },
			memy.ErrUnauthorized, 2,
		},
		"snapshot disappeared": {
			2, func(h host) { h.sources.Remove(h.scope, snapshot("v3").ID) }, memy.ErrSourceUnavailable, 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) {
				// Arrange: the author waits for an answer.
				if err := h.sources.Put(h.scope, snapshot("v3")); err != nil {
					t.Fatal(err)
				}
				waiting := third(c.expected)
				h.clock.Advance(48 * time.Hour)
				c.change(h)
				// Act.
				err := h.publish(t.Context(), waiting)
				// Assert.
				if !errors.Is(err, c.want) || errors.Is(err, errAsk) != errors.Is(c.want, errAsk) {
					t.Fatal(err)
				}
				r, err := h.read(t.Context(), november(), time.Time{})
				if err != nil || r.Revision != c.current {
					t.Fatalf("%+v %v", r, err)
				}
			})
		})
	}
}

// changes lists what may happen to the text while its author thinks.
func changes() map[string]func(*testing.T, host) {
	return map[string]func(*testing.T, host){
		"dispute by another record": func(t *testing.T, h host) { h.dispute(t) },
		"dispute that was corrected": func(t *testing.T, h host) {
			h.dispute(t)
			h.correctObjection(t)
		},
		"dispute that was withdrawn": func(t *testing.T, h host) {
			h.dispute(t)
			h.withdraw(t, "letter/"+disputeID)
		},
		"dispute under the same ID":  func(t *testing.T, h host) { h.another(t, memy.Conflict) },
		"addition under the same ID": func(t *testing.T, h host) { h.another(t, memy.Append) },
		"replacement by another record": func(t *testing.T, h host) {
			h.other(t, "explanation/rent-and-services", memy.Supersede)
		},
		"withdrawal": func(t *testing.T, h host) { h.withdraw(t, snapshot("v2").ID) },
		"changed source": func(t *testing.T, h host) {
			changed := snapshot("v2")
			changed.Revision = "2"
			h.supply(t, changed)
		},
	}
}

// TestChangedTextIsNotReplaced asks and writes nothing, also for a first text.
func TestChangedTextIsNotReplaced(t *testing.T) {
	for name, change := range changes() {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) {
				// Arrange.
				h.supply(t, snapshot("v3"))
				change(t, h)
				before := h.epoch(t)
				for _, expected := range []memy.Version{0, 2} {
					// Act.
					err := h.publish(t.Context(), newDraft("v3", "a refund is expected", expected, on("2026-12-10")))
					// Assert.
					if !errors.Is(err, errAsk) {
						t.Fatalf("expected revision %d: %v", expected, err)
					}
				}
				if after := h.epoch(t); after != before {
					t.Fatalf("records before %s, after %s", before, after)
				}
			})
		})
	}
}

// epoch prints every revision that is readable with its state, disputed ones too.
func (h host) epoch(t *testing.T) string {
	t.Helper()
	var all []string
	for _, id := range []string{rentRecord, disputeID, "explanation/rent-and-services"} {
		r, err := h.engine.Get(t.Context(), accountant, h.scope, id,
			memy.ReadOptions{Purpose: reading, IncludeConflicts: true})
		all = append(all, fmt.Sprintf("%s@%d %s %v", id, r.Revision, r.State, err))
	}
	return strings.Join(all, "; ")
}

// TestAnswerIsANewDraft publishes the answer of an author who was asked.
func TestAnswerIsANewDraft(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		h.other(t, "explanation/car", memy.Append)
		h.supply(t, snapshot("v3"))
		if err := h.publish(
			t.Context(), newDraft("v3", "a refund is expected", 1, on("2026-12-10"))); !errors.Is(err, errAsk) {
			t.Fatal(err)
		}
		// The rest of the scope lives on while the author thinks.
		h.clock.Advance(48 * time.Hour)
		h.withdraw(t, "letter/explanation/car")
		h.allow("rights/v2")
		answer := newDraft("v3", "the refund came", 2, on("2026-12-12"))
		answer.id = "v3-answer"
		// Act: the reply of the first call is lost, the same draft is sent twice.
		for range 2 {
			if err := h.publish(t.Context(), answer); err != nil {
				t.Fatal(err)
			}
			h.clock.Advance(time.Hour)
		}
		// Assert.
		r, err := h.read(t.Context(), november(), time.Time{})
		if err != nil || r.Revision != 3 || r.Payload != answer.text {
			t.Fatalf("%+v %v", r, err)
		}
	})
}

func (h host) supply(t *testing.T, source memy.Source[Report]) {
	t.Helper()
	if err := h.sources.Put(h.scope, source); err != nil {
		t.Fatal(err)
	}
}

func (h host) withdraw(t *testing.T, source string) {
	t.Helper()
	if err := h.forget(t.Context(), source); err != nil {
		t.Fatal(err)
	}
}

// TestDraftsAtOnce has several authors who have seen the same revision.
func TestDraftsAtOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		h.supply(t, snapshot("v3"))
		const authors = 6
		results := make(chan error, authors)
		// Act.
		for i := range authors {
			text := newDraft("v3", fmt.Sprintf("opinion %d", i), 2, on("2026-12-10"))
			text.id = fmt.Sprintf("author-%d", i)
			go func() { results <- h.publish(t.Context(), text) }()
		}
		// Assert: one text is recorded, the others ask.
		saved := 0
		for range authors {
			if err := <-results; err == nil {
				saved++
			} else if !errors.Is(err, errAsk) {
				t.Error(err)
			}
		}
		if r, err := h.read(t.Context(), november(), time.Time{}); saved != 1 || err != nil || r.Revision != 3 {
			t.Fatalf("%d saved, %+v %v", saved, r, err)
		}
	})
}

// TestChangeDuringWrite changes the scope before Remember, Accept and Commit.
func TestChangeDuringWrite(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*testing.T, host)
		want   []error // the first call, then the same draft again
	}{
		"deletion of another record": {
			func(t *testing.T, h host) { h.withdraw(t, "letter/explanation/car") }, []error{nil, nil},
		},
		"another text": {
			func(t *testing.T, h host) { h.another(t, memy.Supersede) }, []error{errAsk, errAsk},
		},
		"withdrawal of the text": {
			func(t *testing.T, h host) { h.withdraw(t, snapshot("v2").ID) }, []error{errAsk, errAsk},
		},
		"an objection is not noticed": {
			func(t *testing.T, h host) { h.dispute(t) }, []error{nil, nil},
		},
		"a changed source of the old text is not noticed": {
			func(t *testing.T, h host) {
				changed := snapshot("v2")
				changed.Revision = "2"
				h.supply(t, changed)
			}, []error{nil, nil},
		},
		"a changed snapshot of the draft": {
			func(t *testing.T, h host) {
				changed := snapshot("v3")
				changed.Revision = "2"
				h.supply(t, changed)
			}, []error{errAsk, errAsk},
		},
	} {
		for step, operation := range []string{"Remember", "Accept", "Commit"} {
			t.Run(name+" before "+operation, func(t *testing.T) {
				eachPause(t, func(t *testing.T, h host, p *pause) {
					// Arrange.
					h.other(t, "explanation/car", memy.Append)
					h.supply(t, snapshot("v3"))
					text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
					p.left, p.change = step+1, func() { c.change(t, h) }
					for _, want := range c.want {
						// Act and assert.
						if err := h.publish(t.Context(), text); !errors.Is(err, want) {
							t.Fatal(err)
						}
					}
					r, err := h.read(t.Context(), november(), time.Time{})
					if recorded := err == nil && r.Payload == text.text; recorded != (c.want[0] == nil) {
						t.Fatalf("%+v %v", r, err)
					}
				})
			})
		}
	}
}

// TestUnfinishedDeletion of another record is a reason to wait, not to ask.
func TestUnfinishedDeletion(t *testing.T) {
	for step, operation := range []string{"publish", "Remember", "Accept", "Commit"} {
		t.Run("before "+operation, func(t *testing.T) {
			eachPause(t, func(t *testing.T, h host, p *pause) {
				// Arrange.
				h.other(t, "explanation/car", memy.Append)
				h.supply(t, snapshot("v3"))
				text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
				request := deletion("letter/explanation/car")
				request.Limit = 1
				begin := func() { h.begin(t, request) }
				if step == 0 {
					begin()
				}
				p.left, p.change = step, begin
				// Act.
				err := h.publish(t.Context(), text)
				// Assert.
				if !errors.Is(err, memy.ErrMaintenance) || errors.Is(err, errAsk) {
					t.Fatal(err)
				}
				if err = h.finish(t.Context(), request); err != nil {
					t.Fatal(err)
				}
				if err = h.publish(t.Context(), text); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// begin makes only the first step of a deletion.
func (h host) begin(t *testing.T, request memy.ForgetRequest) {
	t.Helper()
	receipt, err := h.engine.Forget(t.Context(), accountant, h.scope, reading, request)
	if err != nil || receipt.State == memy.PurgeComplete {
		t.Fatal(receipt.State, err)
	}
}

// TestDeletionAtOnce publishes while another record is being deleted.
func TestDeletionAtOnce(t *testing.T) {
	for range 10 {
		eachStore(t, func(t *testing.T, h host) {
			// Arrange.
			h.other(t, "explanation/car", memy.Append)
			h.supply(t, snapshot("v3"))
			text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
			deleted := make(chan error, 1)
			go func() { deleted <- h.forget(t.Context(), "letter/explanation/car") }()
			// Act.
			first := h.publish(t.Context(), text)
			if err := <-deleted; err != nil {
				t.Fatal(err)
			}
			// Assert.
			if first != nil && (errors.Is(first, errAsk) || !errors.Is(first, memy.ErrMaintenance)) {
				t.Fatal(first)
			}
			if err := h.publish(t.Context(), text); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestExpiryDuringWrite is not noticed after the check.
func TestExpiryDuringWrite(t *testing.T) {
	for step, want := range []error{errAsk, nil, nil, nil} {
		eachPause(t, func(t *testing.T, h host, p *pause) {
			// Arrange: the text that the author has seen expires.
			h.revision(
				t,
				2,
				memy.Supersede,
				h.clock.Now().Add(time.Hour),
				memy.RevisionRef{RecordID: rentRecord, Revision: 2},
			)
			h.supply(t, snapshot("v3"))
			text := newDraft("v3", "a refund is expected", 3, on("2026-12-10"))
			expire := func() { h.clock.Advance(2 * time.Hour) }
			if step == 0 {
				expire()
			}
			p.left, p.change = step, expire
			// Act and assert.
			if err := h.publish(t.Context(), text); !errors.Is(err, want) {
				t.Fatal(step, err)
			}
		})
	}
}

// TestNewRightsDuringWrite needs only a repeated call.
func TestNewRightsDuringWrite(t *testing.T) {
	eachPause(t, func(t *testing.T, h host, p *pause) {
		// Arrange.
		h.supply(t, snapshot("v3"))
		text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
		p.left, p.change = 3, func() { h.allow("rights/v2") }
		// Act.
		first := h.publish(t.Context(), text)
		second := h.publish(t.Context(), text)
		// Assert.
		if !errors.Is(first, memy.ErrStaleAcceptance) || errors.Is(first, errAsk) || second != nil {
			t.Fatal(first, second)
		}
	})
}

// TestInterruptedDraft stops between the proposal and the approval.
func TestInterruptedDraft(t *testing.T) {
	for name, change := range map[string]func(*testing.T, host){
		"nothing changed":            func(*testing.T, host) {},
		"another record was deleted": func(t *testing.T, h host) { h.withdraw(t, "letter/explanation/car") },
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) {
				// Arrange.
				h.other(t, "explanation/car", memy.Append)
				h.supply(t, snapshot("v3"))
				text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
				h.policy.Grant(accountant, h.scope, "rights/v1", memy.ActionRead, memy.ActionPropose)
				if err := h.publish(t.Context(), text); !errors.Is(err, memy.ErrUnauthorized) {
					t.Fatal(err)
				}
				h.allow("rights/v1")
				change(t, h)
				h.clock.Advance(time.Hour)
				// Act and assert.
				if err := h.publish(t.Context(), text); err != nil {
					t.Fatal(err)
				}
				h.expect(t, november(), on("2026-12-05"), 2, nil)
				if r, err := h.read(t.Context(), november(), time.Time{}); err != nil || r.Revision != 3 {
					t.Fatalf("%+v %v", r, err)
				}
			})
		})
	}
}

// TestLostReply sends a recorded draft again after the scope around it changed.
func TestLostReply(t *testing.T) {
	for name, change := range map[string]func(*testing.T, host){
		"rights":   func(_ *testing.T, h host) { h.allow("rights/v2") },
		"deletion": func(t *testing.T, h host) { h.withdraw(t, "letter/explanation/car") },
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) {
				// Arrange.
				h.other(t, "explanation/car", memy.Append)
				h.supply(t, snapshot("v3"))
				text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
				if err := h.publish(t.Context(), text); err != nil {
					t.Fatal(err)
				}
				change(t, h)
				// Act.
				err := h.publish(t.Context(), text)
				// Assert.
				r, readErr := h.read(t.Context(), november(), time.Time{})
				if err != nil || readErr != nil || r.Revision != 3 {
					t.Fatalf("%+v %v %v", r, err, readErr)
				}
				// Another text or another snapshot is not taken for the recorded one.
				other := text
				other.id, other.text.Reason = "other-text", "something else"
				moved := text
				moved.id, moved.version = "other-snapshot", "v2"
				for _, d := range []draft{other, moved} {
					if err = h.publish(t.Context(), d); !errors.Is(err, errAsk) {
						t.Fatal(d.id, err)
					}
				}
			})
		})
	}
}

// TestReplacedByAnotherRecord shows the limit of the walk by dates.
func TestReplacedByAnotherRecord(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		h.replace(t, "explanation/rent-and-services")
		// Act.
		all, err := h.versions(t.Context())
		// Assert: no newest version to start from, but a known date still works.
		if !errors.Is(err, memy.ErrNotFound) || len(all) != 0 {
			t.Fatalf("%+v %v", all, err)
		}
		h.expect(t, november(), on("2026-12-05"), 2, nil)
	})
}

// TestWalkAfterSettledDispute has a complete chain with a past dispute.
func TestWalkAfterSettledDispute(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange: a separate decision replaces both opinions.
		h.dispute(t)
		h.another(t, memy.Supersede, memy.RevisionRef{RecordID: disputeID, Revision: 1})
		// Act.
		all, err := h.versions(t.Context())
		// Assert: the past dispute stays visible in the chain.
		if err != nil || len(all) != 3 || all[0].State != memy.Active || all[1].State != memy.Conflicted ||
			all[1].Revision != 2 || all[2].Revision != 1 {
			t.Fatalf("%+v %v", all, err)
		}
	})
}

func TestVersionsWithoutJournal(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Act.
		all, err := h.versions(t.Context())
		// Assert.
		if err != nil || len(all) != 2 || all[0].Revision != 2 || all[1].Revision != 1 {
			t.Fatalf("%+v %v", all, err)
		}
	})
}

// TestWalkReportsGap has a text that was replaced by another record and then
// continued under its own ID.
func TestWalkReportsGap(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		h.other(t, "explanation/rent-and-services", memy.Supersede)
		h.another(t, memy.Append)
		h.expect(t, november(), on("2026-12-02"), 1, nil)
		// Act.
		all, err := h.versions(t.Context())
		// Assert: a part of the chain is not returned as the whole chain.
		if !errors.Is(err, memy.ErrNotFound) || len(all) != 0 {
			t.Fatalf("%+v %v", all, err)
		}
	})
}

// TestExpiredVersions shows which hidden version the walk can notice.
func TestExpiredVersions(t *testing.T) {
	for name, c := range map[string]struct {
		mode  memy.ReconcileMode
		first memy.Version
		want  error
	}{
		"an addition is not noticed":           {memy.Append, 2, nil},
		"an objection is not noticed":          {memy.Conflict, 2, nil},
		"a link of the chain is not forgotten": {memy.Supersede, 0, memy.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) {
				// Arrange: the newest revision expires.
				var related []memy.RevisionRef
				if c.mode != memy.Append {
					related = append(related, memy.RevisionRef{RecordID: rentRecord, Revision: 2})
				}
				h.revision(t, 2, c.mode, h.clock.Now().Add(time.Hour), related...)
				h.clock.Advance(2 * time.Hour)
				// Act.
				all, err := h.versions(t.Context())
				// Assert.
				if !errors.Is(err, c.want) || (c.want == nil && (len(all) != 2 || all[0].Revision != c.first)) {
					t.Fatalf("%+v %v", all, err)
				}
			})
		})
	}
}

// TestExpiredLinkInside has an expired revision between readable ones.
func TestExpiredLinkInside(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		h.revision(
			t,
			2,
			memy.Supersede,
			h.clock.Now().Add(time.Hour),
			memy.RevisionRef{RecordID: rentRecord, Revision: 2},
		)
		h.clock.Advance(2 * time.Hour)
		h.revision(t, 3, memy.Supersede, time.Time{}, memy.RevisionRef{RecordID: rentRecord, Revision: 3})
		h.expect(t, november(), on("2026-12-05"), 2, nil)
		// Act and assert.
		if all, err := h.versions(t.Context()); !errors.Is(err, memy.ErrNotFound) || len(all) != 0 {
			t.Fatalf("%+v %v", all, err)
		}
	})
}

func TestCodecVersions(t *testing.T) {
	for name, c := range map[string]struct {
		payload memy.Codec[Explanation]
		report  memy.Codec[Report]
	}{
		"payload": {memy.JSONCodec[Explanation]{}, reportCodec{}},
		"report":  {explanationCodec{}, memy.JSONCodec[Report]{}},
	} {
		t.Run(name, func(t *testing.T) { refuseCodec(t, c.payload, c.report) })
	}
}

func refuseCodec(t *testing.T, payload memy.Codec[Explanation], report memy.Codec[Report]) {
	t.Helper()
	// Arrange: another build reads the same store with a stock codec.
	store := memory.New()
	h, err := newHost(store)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.story(t.Context()); err != nil {
		t.Fatal(err)
	}
	other, err := memy.New(memy.Config[Explanation, Report, string]{
		Store: store, Authority: h.policy, Sources: h.sources, Clock: h.clock,
		Retention:    reference.Retain[Explanation]{Version: "retention/v1"},
		PayloadCodec: payload, ReferenceCodec: report, Sinks: []memy.Sink{h.index},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Act.
	_, err = other.Get(t.Context(), accountant, h.scope, rentRecord, dates(november(), time.Time{}))
	// Assert.
	if !errors.Is(err, memy.ErrSchema) {
		t.Fatal(err)
	}
}

func TestRun(t *testing.T) {
	if err := run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

var errDisk = errors.New("disk failure")

// failing refuses one read of the store, counted from the moment when left is set.
type failing struct {
	memy.Store

	left int
}

func (f *failing) wrap(fn func(memy.Bucket) error) func(memy.Bucket) error {
	return func(b memy.Bucket) error { return fn(failingBucket{b, f}) }
}

func (f *failing) View(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	return f.Store.View(ctx, scope, f.wrap(fn))
}

func (f *failing) FencedView(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	return f.Store.FencedView(ctx, scope, f.wrap(fn))
}

func (f *failing) Update(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	return f.Store.Update(ctx, scope, f.wrap(fn))
}

type failingBucket struct {
	memy.Bucket

	store *failing
}

func (b failingBucket) Get(key string) (memy.Value, error) {
	b.store.left--
	if b.store.left == 0 {
		return memy.Value{}, errDisk
	}
	return b.Bucket.Get(key)
}

// TestFailedReadIsNotAQuestion refuses every read of one publication in turn. The
// author is not asked about a failure, and the same draft is accepted afterwards.
func TestFailedReadIsNotAQuestion(t *testing.T) {
	for read, failed := 1, true; failed; read++ {
		// Arrange.
		store := &failing{Store: memory.New()}
		h, err := newHost(store)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.story(t.Context()); err != nil {
			t.Fatal(err)
		}
		h.supply(t, snapshot("v3"))
		h.clock.Set(on("2026-12-10"))
		text := newDraft("v3", "a refund is expected", 2, on("2026-12-10"))
		// Act.
		store.left = read
		err = h.publish(t.Context(), text)
		failed = store.left <= 0
		store.left = 0
		// Assert.
		if failed && (!errors.Is(err, errDisk) || errors.Is(err, errAsk)) {
			t.Errorf("read %d: %v", read, err)
		}
		if err = h.publish(t.Context(), text); err != nil {
			t.Fatalf("read %d: %v", read, err)
		}
	}
}
