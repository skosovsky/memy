package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
	"github.com/skosovsky/memy/store/sqlite"
)

func eachStore(t *testing.T, run func(*testing.T, desk)) {
	t.Helper()
	open := func(t *testing.T, store memy.Store) {
		t.Helper()
		copies, err := checkpoint.Open(t.Context(), filepath.Join(t.TempDir(), "copies.db"), "copies")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if failure := errors.Join(store.Close(), copies.Close()); failure != nil {
				t.Error(failure)
			}
		})
		d, err := newDesk(store, copies)
		if err != nil {
			t.Fatal(err)
		}
		run(t, d)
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

func (d desk) note(t *testing.T, source, id string, p Preference, previous memy.Version) memy.RevisionRef {
	t.Helper()
	s := statement{source: source, id: id, text: p, previous: previous, at: d.clock.Now()}
	ref, err := d.observe(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	d.clock.Advance(time.Minute)
	return ref
}

func (d desk) context(
	t *testing.T,
	p *pins,
	found []memy.RevisionRef,
	limit uint64,
) (memy.EpochFence, delivery, []notice) {
	t.Helper()
	fence, result, notices, err := d.deliver(t.Context(), owner, p, found, limit)
	if err != nil {
		t.Fatal(err)
	}
	return fence, result, notices
}

func names(result delivery) string {
	var all []string
	for _, p := range result.Projections {
		all = append(all, p.RecordID)
	}
	for _, o := range result.Omissions {
		all = append(all, "-"+o.Ref.RecordID+":"+o.Reason)
	}
	return strings.Join(all, " ")
}

func (d desk) facts(t *testing.T) (memy.RevisionRef, memy.RevisionRef, memy.RevisionRef) {
	t.Helper()
	return d.note(t, "1", "a-found", Preference{Topic: "time", Rule: "after 18:00"}, 0),
		d.note(t, "2", "m-long", Preference{Topic: "address", Rule: strings.Repeat("long ", 200)}, 0),
		d.note(t, "3", "z-pinned", Preference{Topic: callsTopic, Rule: "call", Not: true, Except: "weekends"}, 0)
}

func TestPinsShareTheBudget(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		found, long, pinned := d.facts(t)
		p := &pins{}
		p.add(pinned)
		p.add(pinned)
		_, all, _ := d.context(t, p, []memy.RevisionRef{found, long, pinned}, wide)
		if names(all) != "z-pinned a-found m-long" {
			t.Fatal(names(all))
		}
		one, err := json.Marshal(all)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			limit uint64
			want  string
			state pinState
		}{
			{uint64(len(one)), "z-pinned a-found m-long", shown},
			{uint64(len(one)) - 1, "z-pinned a-found -m-long:budget", shown},
			{1300, "z-pinned -a-found:budget -m-long:oversized", shown},
		} {
			// Act.
			_, result, notices := d.context(t, p, []memy.RevisionRef{found, long}, c.limit)
			// Assert: pinned and found facts pay from the same budget for the whole body.
			raw, err := json.Marshal(result)
			if err != nil || uint64(len(raw)) > c.limit || result.Budget.Used != uint64(len(raw)) {
				t.Fatalf("%d bytes of %d, %+v, %v", len(raw), c.limit, result.Budget, err)
			}
			if names(result) != c.want || len(notices) != 1 || notices[0].state != c.state {
				t.Fatalf("limit %d: %s %+v", c.limit, names(result), notices)
			}
		}
		// A pin that does not fit is reported and is not forced into the context.
		q := &pins{}
		q.add(long)
		_, result, notices := d.context(t, q, []memy.RevisionRef{found}, 1300)
		if names(result) != "a-found -m-long:oversized" ||
			notices[0] != (notice{pin: long, state: omitted, reason: memy.OmittedOversized}) {
			t.Fatalf("%s %+v", names(result), notices)
		}
	})
}

func TestSavedDeliveryDependsOnOmittedPin(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		found, long, _ := d.facts(t)
		p := &pins{}
		p.add(long)
		fence, result, _ := d.context(t, p, []memy.RevisionRef{found}, 1300)
		key, err := d.save(t.Context(), fence, "context", result)
		if err != nil {
			t.Fatal(err)
		}
		read, err := d.saved(t.Context(), key)
		if err != nil || names(read.Value) != names(result) {
			t.Fatalf("%+v %v", read, err)
		}
		// Act: the omitted pinned fact is withdrawn.
		if err = d.forget(
			t.Context(),
			"forget",
			memy.Selector{Kind: memy.SelectRecord, ID: long.RecordID},
		); err != nil {
			t.Fatal(err)
		}
		// Assert.
		if _, err = d.copies.Load(t.Context(), d.scope, key); !errors.Is(err, memy.ErrNotFound) {
			t.Fatalf("the copy survived: %v", err)
		}
		if read, err = d.saved(t.Context(), key); err == nil {
			t.Fatalf("the copy is readable: %+v", read)
		}
		_, result, notices := d.context(t, p, []memy.RevisionRef{found}, 1300)
		if names(result) != "a-found" || notices[0] != (notice{pin: long, state: unavailable}) {
			t.Fatalf("%s %+v", names(result), notices)
		}
	})
}

func TestSaveChecksOmittedPin(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		found, long, _ := d.facts(t)
		p := &pins{}
		p.add(long)
		fence, result, _ := d.context(t, p, []memy.RevisionRef{found}, 1300)
		// Act: the source of the omitted fact changes before the copy is written.
		changed := message("2")
		changed.Revision = "2"
		if err := d.sources.Put(d.scope, changed); err != nil {
			t.Fatal(err)
		}
		key, err := d.save(t.Context(), fence, "context", result)
		// Assert.
		if err == nil || key != "" {
			t.Fatalf("saved %q", key)
		}
	})
}

func TestReplacementNeedsAChoice(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		old := d.note(t, "1", "address", Preference{Topic: "address", Rule: "yard"}, 0)
		p := &pins{}
		p.add(old)
		newer := d.note(t, "2", "address", Preference{Topic: "address", Rule: "street"}, old.Revision)
		// Act.
		_, result, notices := d.context(t, p, nil, wide)
		// Assert: the newer text is offered, not shown in place of the pinned one.
		if names(result) != "" || notices[0] != (notice{pin: old, state: replaced, newer: newer}) {
			t.Fatalf("%s %+v", names(result), notices)
		}
		p.replace(old, notices[0].newer)
		_, result, notices = d.context(t, p, nil, wide)
		if len(result.Projections) != 1 || result.Projections[0].Output.Rule != "street" || notices[0].state != shown {
			t.Fatalf("%+v %+v", result, notices)
		}
		// Removing the pin withdraws nothing.
		p.remove(newer)
		_, result, notices = d.context(t, p, nil, wide)
		if names(result) != "" || len(notices) != 0 {
			t.Fatalf("%s %+v", names(result), notices)
		}
		if r, err := d.get(t.Context(), "address"); err != nil || r.Revision != newer.Revision {
			t.Fatalf("%+v %v", r, err)
		}
	})
}

func TestPinGivesNoRights(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		_, _, pinned := d.facts(t)
		p := &pins{}
		p.add(pinned)
		p.add(memy.RevisionRef{RecordID: "no-such-secret", Revision: 1})
		// Act.
		_, result, notices, err := d.deliver(t.Context(), guest, p, nil, wide)
		// Assert: the refusal does not say which of the pins exists.
		if !errors.Is(err, memy.ErrUnauthorized) || len(notices) != 0 || names(result) != "" ||
			strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "z-pinned") {
			t.Fatalf("%s %+v %v", names(result), notices, err)
		}
		// A revision of another scope is absent for the owner too.
		other := d
		other.scope.Subject = "client-2"
		d.policy.Grant(owner, other.scope, "rights/v1", memy.ActionRead)
		_, result, notices = other.context(t, p, nil, wide)
		if names(result) != "" || notices[0].state != unavailable || notices[1].state != unavailable {
			t.Fatalf("%s %+v", names(result), notices)
		}
	})
}

// same has one exception, one repetition and one contradiction.
func (d desk) same(t *testing.T) []memy.RevisionRef {
	t.Helper()
	call := Preference{Topic: callsTopic, Rule: callFirst, Except: "weekends"}
	return []memy.RevisionRef{
		d.note(t, "c-1", "c-1", call, 0), d.note(t, "c-2", "c-2", call, 0),
		d.note(t, "c-3", "c-3", Preference{Topic: callsTopic, Rule: callFirst, Not: true}, 0),
	}
}

type reviewed struct {
	mode     memy.ConsolidationMode
	provider memy.Consolidator[Preference, string]
	want     review
	inputs   int
}

func TestSummaryIsReviewedBeforeItExists(t *testing.T) {
	for _, c := range []reviewed{
		{memy.ExactDedup, nil, review{
			summary: "calls: call before delivery, except weekends", sources: "message/c-1, message/c-2",
		}, 2},
		{memy.DomainMerge, newest(), review{
			summary: "calls: not call before delivery", sources: "message/c-1, message/c-2, message/c-3",
			losses: "not included: calls: call before delivery, except weekends; " +
				"not included: calls: call before delivery, except weekends",
			uncertainties: "the statements disagree",
		}, 3},
		{memy.SemanticMerge, careless(), review{
			summary: "calls: call before delivery", sources: "message/c-1, message/c-2, message/c-3",
			hidden: []string{
				"calls: call before delivery, except weekends", "calls: call before delivery, except weekends",
				"calls: not call before delivery",
			},
		}, 3},
	} {
		t.Run(string(c.mode), func(t *testing.T) {
			eachStore(t, func(t *testing.T, d desk) { d.reviewed(t, c) })
		})
	}
}

func (d desk) reviewed(t *testing.T, c reviewed) {
	t.Helper()
	// Arrange.
	inputs := d.same(t)
	before := d.stored(t)
	if _, err := d.summarize(
		t.Context(), "early", c.mode, inputs[:2], usualBudget(), c.provider); !errors.Is(err, errNotDue) {
		t.Fatal(err)
	}
	// Act.
	proposals, err := d.summarize(t.Context(), "summary", c.mode, inputs, usualBudget(), c.provider)
	if err != nil || len(proposals) != 1 {
		t.Fatalf("%+v %v", proposals, err)
	}
	got, err := d.examine(t.Context(), proposals[0])
	if err != nil {
		t.Fatal(err)
	}
	// Assert: the person sees everything, and nothing new is known yet.
	if !reflect.DeepEqual(got, c.want) {
		t.Fatalf("\n got %+v\nwant %+v", got, c.want)
	}
	if len(proposals[0].Suggestion.Lineage) != c.inputs || d.stored(t) != before {
		t.Fatalf("lineage %v, stored %s", proposals[0].Suggestion.Lineage, d.stored(t))
	}
	// After an explicit decision the summary lives as long as its inputs.
	saved, err := d.apply(t.Context(), "summary", proposals[0])
	if err != nil || saved.Revision != 1 {
		t.Fatalf("%+v %v", saved, err)
	}
	if after := d.stored(t); !strings.HasPrefix(after, before) || after == before {
		t.Fatalf("before %s, after %s", before, after)
	}
	if err = d.forget(t.Context(), "forget", memy.Selector{Kind: memy.SelectSource, ID: "message/c-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err = d.get(t.Context(), "summary"); !errors.Is(err, memy.ErrNotFound) {
		t.Fatalf("the summary survived its source: %v", err)
	}
	if _, err = d.get(t.Context(), "c-3"); err != nil {
		t.Fatalf("an independent observation disappeared: %v", err)
	}
}

// stored prints every readable record in the order of its ID.
func (d desk) stored(t *testing.T) string {
	t.Helper()
	page, err := d.engine.Snapshot(t.Context(), owner, d.scope, memy.SnapshotOptions{
		Read: memy.ReadOptions{Purpose: helping}, Limit: 100, MaxBytes: 1 << 20,
	})
	if err != nil || !page.Complete {
		t.Fatalf("%+v %v", page, err)
	}
	var all []string
	for _, r := range page.Records {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, r.ID+string(raw))
	}
	slices.Sort(all)
	return strings.Join(all, "\n")
}

func TestSummaryRefusals(t *testing.T) {
	small := func(change func(*memy.Budget)) memy.Budget {
		b := usualBudget()
		change(&b)
		return b
	}
	for name, c := range map[string]struct {
		budget memy.Budget
		during func(*testing.T, desk)
		want   error
	}{
		"input":  {small(func(b *memy.Budget) { b.InputBytes = 10 }), nil, memy.ErrBudget},
		"output": {small(func(b *memy.Budget) { b.OutputBytes = 10 }), nil, memy.ErrBudget},
		"cost":   {small(func(b *memy.Budget) { b.CostUnits = 2 }), nil, memy.ErrBudget},
		"correction": {usualBudget(), func(t *testing.T, d desk) {
			d.note(t, "c-1b", "c-1", Preference{Topic: callsTopic, Rule: "write a message"}, 1)
		}, memy.ErrStaleInput},
		"withdrawal": {usualBudget(), func(t *testing.T, d desk) {
			if err := d.forget(t.Context(), "forget", memy.Selector{Kind: memy.SelectRecord, ID: "c-1"}); err != nil {
				t.Fatal(err)
			}
		}, memy.ErrStaleInput},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, d desk) {
				// Arrange.
				inputs := d.same(t)
				before := d.stored(t)
				provider := reference.MergeFunc[Preference, string](
					func(ctx context.Context, records []record, b memy.Budget) (merged, error) {
						if c.during != nil {
							c.during(t, d)
							before = d.stored(t)
						}
						return careless().Merge(ctx, records, b)
					})
				// Act.
				proposals, err := d.summarize(t.Context(), "summary", memy.SemanticMerge, inputs, c.budget, provider)
				// Assert.
				if !errors.Is(err, c.want) || len(proposals) != 0 || d.stored(t) != before {
					t.Fatalf("%+v %v", proposals, err)
				}
			})
		})
	}
}

func TestLateApprovalAfterCorrection(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange: the proposal waits while one input is corrected.
		proposals, err := d.summarize(
			t.Context(), "summary", memy.DomainMerge, d.same(t), usualBudget(), newest())
		if err != nil {
			t.Fatal(err)
		}
		d.note(t, "c-1b", "c-1", Preference{Topic: callsTopic, Rule: "write a message"}, 1)
		// Act.
		_, reviewErr := d.examine(t.Context(), proposals[0])
		_, err = d.apply(t.Context(), "summary", proposals[0])
		// Assert.
		if !errors.Is(reviewErr, memy.ErrStaleInput) || !errors.Is(err, memy.ErrStaleInput) {
			t.Fatalf("review %v, apply %v", reviewErr, err)
		}
		if _, err = d.get(t.Context(), "summary"); !errors.Is(err, memy.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

// TestStatementIsSentAgain has a lost reply: the same statement comes later.
func TestStatementIsSentAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		s := statement{source: "1", id: "time", text: Preference{Topic: "time"}, previous: 0, at: d.clock.Now()}
		for range 2 {
			// Act and assert.
			if ref, err := d.observe(t.Context(), s); err != nil || ref.Revision != 1 {
				t.Fatalf("%+v %v", ref, err)
			}
			d.clock.Advance(time.Hour)
		}
	})
}

// TestLossesAreNotHidden has losses that look reported but are not.
func TestLossesAreNotHidden(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange: the provider names the longer prohibition and drops the shorter one and a whole topic.
		short := Preference{Topic: callsTopic, Rule: callFirst, Not: true}
		long := short
		long.Except = "weekends"
		time := Preference{Topic: "time", Rule: "deliver after 18:00", Not: true}
		inputs := []memy.RevisionRef{
			d.note(t, "l-1", "l-1", short, 0), d.note(t, "l-2", "l-2", long, 0), d.note(t, "l-3", "l-3", time, 0),
		}
		provider := reference.MergeFunc[Preference, string](
			func(ctx context.Context, records []record, b memy.Budget) (merged, error) {
				result, err := careless().Merge(ctx, records, b)
				if err != nil {
					return merged{}, err
				}
				result.Suggestions[0].Payload = Preference{Topic: callsTopic, Rule: callFirst}
				result.Suggestions[0].Losses = []string{leftOut + words(long)}
				return result, nil
			})
		proposals, err := d.summarize(t.Context(), "summary", memy.SemanticMerge, inputs, usualBudget(), provider)
		if err != nil {
			t.Fatal(err)
		}
		// Act.
		got, err := d.examine(t.Context(), proposals[0])
		if err != nil {
			t.Fatal(err)
		}
		missing, err := d.missing(t.Context(), inputs, proposals)
		// Assert.
		if err != nil || !slices.Equal(got.hidden, []string{words(short)}) ||
			!slices.Equal(missing, []string{words(time)}) {
			t.Fatalf("hidden %q, missing %q, %v", got.hidden, missing, err)
		}
		// The check refuses inputs that changed after the summary.
		d.note(t, "l-3b", "l-3", time, 1)
		if _, err = d.missing(t.Context(), inputs, proposals); !errors.Is(err, memy.ErrStaleInput) {
			t.Fatal(err)
		}
	})
}

func TestKeeps(t *testing.T) {
	for name, c := range map[string]struct {
		summary, said Preference
		want          bool
	}{
		"the same prohibition":     {Preference{Rule: "x", Not: true}, Preference{Rule: "x", Not: true}, true},
		"another prohibition":      {Preference{Rule: "y", Not: true}, Preference{Rule: "x", Not: true}, false},
		"a weakened prohibition":   {Preference{Rule: "x", Not: true, Except: "z"}, Preference{Rule: "x", Not: true}, false},
		"a dropped prohibition":    {Preference{Rule: "x"}, Preference{Rule: "x", Not: true}, false},
		"an invented prohibition":  {Preference{Rule: "x", Not: true}, Preference{Rule: "x"}, false},
		"the same exception":       {Preference{Rule: "x", Except: "z"}, Preference{Rule: "x", Except: "z"}, true},
		"another exception":        {Preference{Rule: "x", Except: "w"}, Preference{Rule: "x", Except: "z"}, false},
		"an exception of a rule y": {Preference{Rule: "y", Except: "z"}, Preference{Rule: "x", Except: "z"}, false},
		"an ordinary statement":    {Preference{Rule: "y", Except: "z"}, Preference{Rule: "x"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := keeps(c.summary, c.said); got != c.want {
				t.Fatal(got)
			}
		})
	}
}

// TestSummaryStopsAfterCorrection corrects an input of a recorded summary.
func TestSummaryStopsAfterCorrection(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		proposals, err := d.summarize(t.Context(), "summary", memy.DomainMerge, d.same(t), usualBudget(), newest())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.apply(t.Context(), "summary", proposals[0]); err != nil {
			t.Fatal(err)
		}
		// Act.
		d.note(t, "c-1b", "c-1", Preference{Topic: callsTopic, Rule: "write a message"}, 1)
		// Assert.
		if _, err = d.get(t.Context(), "summary"); !errors.Is(err, memy.ErrStaleInput) {
			t.Fatal(err)
		}
	})
}

// TestReplacementIsPinnedAlready keeps one place for one revision.
func TestReplacementIsPinnedAlready(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		text := Preference{Topic: "address", Rule: "yard"}
		first := d.note(t, "1", "address", text, 0)
		second := d.note(t, "2", "address", text, first.Revision)
		third := d.note(t, "3", "address", text, second.Revision)
		p := &pins{}
		p.add(first)
		p.add(second)
		_, _, notices := d.context(t, p, nil, wide)
		// Act: both offers are accepted, then one of them again.
		for _, n := range notices {
			p.replace(n.pin, n.newer)
		}
		p.replace(third, third)
		// Assert.
		if _, result, notices := d.context(t, p, nil, wide); len(p.refs) != 1 || p.refs[0] != third ||
			names(result) != "address" || notices[0].state != shown {
			t.Fatalf("%v %s %+v", p.refs, names(result), notices)
		}
	})
}

// TestLastStatementWins records an old statement after the newer one.
func TestLastStatementWins(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		today := d.clock.Now()
		var inputs []memy.RevisionRef
		for i, rule := range []string{"write", "call", "send a letter"} {
			ref, err := d.observe(t.Context(), statement{
				source: rule, id: rule, text: Preference{Topic: callsTopic, Rule: rule}, at: today.AddDate(0, -i, 0),
			})
			if err != nil {
				t.Fatal(err)
			}
			inputs = append(inputs, ref)
		}
		// Act.
		proposals, err := d.summarize(t.Context(), "summary", memy.DomainMerge, inputs, usualBudget(), newest())
		// Assert.
		if err != nil || proposals[0].Suggestion.Payload.Rule != "write" || len(proposals[0].Suggestion.Losses) != 2 {
			t.Fatalf("%+v %v", proposals, err)
		}
	})
}

// TestDeliveryWaitsForDeletion has an unfinished withdrawal of one fact.
func TestDeliveryWaitsForDeletion(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		_, _, pinned := d.facts(t)
		p := &pins{}
		p.add(pinned)
		selector := memy.Selector{Kind: memy.SelectSource, ID: message("1").ID}
		receipt, err := d.engine.Forget(t.Context(), owner, d.scope, helping, memy.ForgetRequest{
			OperationID: "withdraw", Selector: selector, Reason: "the client asked", PolicyVersion: "deletion/v1",
			Limit: 1, MaxBytes: purgeBytes,
		})
		if err != nil || receipt.State == memy.PurgeComplete {
			t.Fatal(receipt.State, err)
		}
		// Act.
		_, _, _, err = d.deliver(t.Context(), owner, p, nil, wide)
		// Assert.
		if !errors.Is(err, memy.ErrMaintenance) {
			t.Fatal(err)
		}
	})
}

// TestUnusablePin leaves the other facts in the delivery.
func TestUnusablePin(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, desk) memy.RevisionRef{
		"disputed fact": func(t *testing.T, d desk) memy.RevisionRef {
			pin := d.note(t, "10", "greeting", Preference{Topic: "greeting", Rule: "by name"}, 0)
			d.dispute(t, pin)
			return pin
		},
		"summary of a corrected fact": func(t *testing.T, d desk) memy.RevisionRef {
			proposals, err := d.summarize(
				t.Context(), "summary", memy.DomainMerge, d.same(t), usualBudget(), newest())
			if err != nil {
				t.Fatal(err)
			}
			pin, err := d.apply(t.Context(), "pinned-summary", proposals[0])
			if err != nil {
				t.Fatal(err)
			}
			d.note(t, "c-1b", "c-1", Preference{Topic: callsTopic, Rule: "write a message"}, 1)
			return pin
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, d desk) {
				// Arrange.
				p := &pins{}
				p.add(prepare(t, d))
				p.add(d.note(t, "11", "time", Preference{Topic: "time", Rule: "after 18:00"}, 0))
				// Act.
				_, result, notices := d.context(t, p, nil, wide)
				// Assert.
				if names(result) != "time" || notices[0].state != unavailable || notices[1].state != shown {
					t.Fatalf("%s %+v", names(result), notices)
				}
			})
		})
	}
}

// dispute records an objection of another source against one fact.
func (d desk) dispute(t *testing.T, ref memy.RevisionRef) {
	t.Helper()
	if err := d.sources.Put(d.scope, message("objection")); err != nil {
		t.Fatal(err)
	}
	p, err := d.engine.Remember(t.Context(), owner, d.scope, "remember-objection", helping, suggestion{
		Payload: Preference{
			Topic: "greeting",
			Rule:  "by surname",
		},
		Sources:    []memy.Source[string]{message("objection")},
		Evidence:   "a letter",
		Extractor:  "manual/v1",
		ObservedAt: d.clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.approve(t.Context(), "commit-objection", "objection", 0, p, memy.Reconciliation{
		Mode: memy.Conflict, PolicyVersion: "preferences/v1", Basis: "a letter", Related: []memy.RevisionRef{ref},
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPinWithoutNewerRevision has nothing to offer instead of the pin.
func TestPinWithoutNewerRevision(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		// Arrange.
		_, _, pinned := d.facts(t)
		p := &pins{}
		p.add(memy.RevisionRef{RecordID: pinned.RecordID, Revision: 9})
		// Act.
		_, result, notices := d.context(t, p, nil, wide)
		// Assert.
		if names(result) != "" || notices[0].state != unavailable || notices[0].newer != (memy.RevisionRef{}) {
			t.Fatalf("%s %+v", names(result), notices)
		}
		// A pin without its source refuses the whole delivery instead of a silent gap.
		p = &pins{}
		p.add(pinned)
		d.sources.Remove(d.scope, message("3").ID)
		if _, _, _, err := d.deliver(t.Context(), owner, p, nil, wide); !errors.Is(err, memy.ErrSourceUnavailable) {
			t.Fatal(err)
		}
	})
}

func TestComparison(t *testing.T) {
	// Act.
	got, err := compare(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Assert the numbers that the README quotes.
	want := []cost{
		{"reset the whole summary", 18, 10908, 4044, 216, 54, 18, 18},
		{"rebuild the changed topic", 18, 2782, 1142, 54, 15, 0, 0},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("\n got %+v\nwant %+v", got, want)
	}
}

func TestShow(t *testing.T) {
	eachStore(t, func(t *testing.T, d desk) {
		if err := d.show(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

var errDisk = errors.New("disk failure")

// failing refuses one read of the store, counted from the moment when left is set.
type failing struct {
	memy.Store

	left int
}

func (f *failing) FencedView(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	return f.Store.FencedView(ctx, scope, func(b memy.Bucket) error { return fn(failingBucket{b, f}) })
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

// TestFailedReadIsNotUnavailable refuses every read of one delivery in turn. A
// failure is returned, it does not look like a pin that cannot be shown.
func TestFailedReadIsNotUnavailable(t *testing.T) {
	// Arrange: a pinned summary has a corrected input, so its state is explained.
	copies, err := checkpoint.Open(t.Context(), filepath.Join(t.TempDir(), "copies.db"), "copies")
	if err != nil {
		t.Fatal(err)
	}
	defer copies.Close()
	store := &failing{Store: memory.New()}
	d, err := newDesk(store, copies)
	if err != nil {
		t.Fatal(err)
	}
	proposals, err := d.summarize(t.Context(), "summary", memy.DomainMerge, d.same(t), usualBudget(), newest())
	if err != nil {
		t.Fatal(err)
	}
	pin, err := d.apply(t.Context(), "pinned-summary", proposals[0])
	if err != nil {
		t.Fatal(err)
	}
	d.note(t, "c-1b", "c-1", Preference{Topic: callsTopic, Rule: "write a message"}, 1)
	p := &pins{refs: []memy.RevisionRef{pin}}
	for read, failed := 1, true; failed; read++ {
		// Act.
		store.left = read
		_, _, notices, err := d.deliver(t.Context(), owner, p, nil, wide)
		failed = store.left <= 0
		store.left = 0
		// Assert.
		if failed != errors.Is(err, errDisk) || !failed && (err != nil || notices[0].state != unavailable) {
			t.Errorf("read %d: %+v %v", read, notices, err)
		}
	}
}
