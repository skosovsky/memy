package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/store/memory"
	"github.com/skosovsky/memy/store/sqlite"
)

func start() time.Time { return time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC) }
func morning() Session { return Session{Scope: client("client-1"), ID: "morning"} }
func usual() Window    { return Window{Quiet: quiet, MaxWait: maxWait, MaxEvents: limit} }

func openHost(t *testing.T, directory string, durable bool) host {
	t.Helper()
	var store memy.Store = memory.New()
	if durable {
		opened, err := sqlite.Open(t.Context(), filepath.Join(directory, "memory.db"), sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		store = opened
	}
	journal, err := OpenJournal(t.Context(), filepath.Join(directory, "journal.db"), identify)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if failure := errors.Join(journal.Close(), store.Close()); failure != nil {
			t.Error(failure)
		}
	})
	h, err := newHost(store, journal, start())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range labelled() {
		h.allow(d.session.Scope)
	}
	return h
}

func eachStore(t *testing.T, run func(*testing.T, host)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { run(t, openHost(t, t.TempDir(), false)) })
	t.Run("sqlite", func(t *testing.T) { run(t, openHost(t, t.TempDir(), true)) })
}

func (h host) say(t *testing.T, s Session, sequence int64, event Text) {
	t.Helper()
	if err := h.sources.Put(s.Scope, source(s, identify(event))); err != nil {
		t.Fatal(err)
	}
	if err := h.journal.Append(t.Context(), s, sequence, event, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

func (h host) at(t *testing.T, s Session, want int64) {
	t.Helper()
	if got, err := h.journal.Position(t.Context(), s); err != nil || got != want {
		t.Fatalf("position %d, want %d, err %v", got, want, err)
	}
}

// echo makes one suggestion per new message and records every request.
type echo struct {
	mu   sync.Mutex
	seen []input
}

func (e *echo) extractor(h host, s Session) extractor {
	return func(_ context.Context, in input) ([]suggestion, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.seen = append(e.seen, in)
		var found []suggestion
		for _, m := range in.New {
			found = append(found, h.wish(s, Wish{Topic: m.Key.ID, Value: m.Value.Text}, m.Key))
		}
		return found, nil
	}
}

func words(messages []Message[Text]) string {
	var all []string
	for _, m := range messages {
		all = append(all, m.Value.Text)
	}
	return strings.Join(all, " ")
}

// own confirms that the proposals are new and cite only their own session.
func (h host) own(t *testing.T, s Session, ids []string, all map[string]bool) {
	t.Helper()
	for _, id := range ids {
		p, err := h.engine.Proposal(t.Context(), operator, s.Scope, id, deliveries)
		if err != nil || p.Suggestion.Sources[0].Reference.Session != s.ID || all[id] {
			t.Fatalf("proposal %+v %v", p, err)
		}
		all[id] = true
	}
}

func TestSeriesAfterPause(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange: two sessions of one client and another client use equal IDs.
		sessions := []Session{
			morning(), {Scope: morning().Scope, ID: "evening"}, {Scope: client("client-2"), ID: "morning"},
		}
		requests := make([]echo, len(sessions))
		for place := range 3 {
			for i, s := range sessions {
				h.say(t, s, int64(place+1), text(strconv.Itoa(place+1), fmt.Sprintf("s%d-%d", i, place+1)))
				// Act: inside the pause nothing is due.
				_, err := h.worker(usual(), requests[i].extractor(h, s)).Step(t.Context(), s, h.clock.Now())
				if !errors.Is(err, errIdle) {
					t.Fatalf("inside the pause: %v", err)
				}
			}
			h.clock.Advance(20 * time.Second)
		}
		h.clock.Advance(10 * time.Second)
		all := make(map[string]bool)
		for i, s := range sessions {
			job := h.worker(usual(), requests[i].extractor(h, s))
			ids, err := job.Step(t.Context(), s, h.clock.Now())
			_, again := job.Step(t.Context(), s, h.clock.Now())
			// Assert.
			if err != nil || len(ids) != 3 || !errors.Is(again, errIdle) {
				t.Fatalf("batch %v %v, repeated %v", ids, err, again)
			}
			if len(requests[i].seen) != 1 ||
				words(requests[i].seen[0].New) != fmt.Sprintf("s%d-1 s%d-2 s%d-3", i, i, i) {
				t.Fatalf("requests %+v", requests[i].seen)
			}
			h.own(t, s, ids, all)
			h.at(t, s, 3)
		}
	})
}

func TestSessionsDoNotShareSources(t *testing.T) {
	// Arrange.
	h := openHost(t, t.TempDir(), false)
	evening := Session{Scope: morning().Scope, ID: "evening"}
	for _, s := range []Session{morning(), evening} {
		h.say(t, s, 1, text("1", "from "+s.ID))
	}
	h.clock.Advance(quiet)
	var ids []string
	for _, s := range []Session{morning(), evening} {
		saved, err := h.worker(usual(), new(echo).extractor(h, s)).Step(t.Context(), s, h.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, saved...)
	}
	// Act.
	h.withdraw(t, morning(), "1")
	// Assert: the same event ID of the other session keeps its fact.
	if _, err := h.engine.Proposal(t.Context(), operator, morning().Scope, ids[0], deliveries); err == nil {
		t.Fatal("the withdrawn proposal is readable")
	}
	p, err := h.engine.Proposal(t.Context(), operator, evening.Scope, ids[1], deliveries)
	if err != nil || p.Suggestion.Payload.Value != "from evening" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestContinuousFlow(t *testing.T) {
	// Arrange: a message every 20 seconds never leaves a pause.
	h := openHost(t, t.TempDir(), false)
	var requests echo
	job := h.worker(usual(), requests.extractor(h, morning()))
	var began []time.Duration
	// Act.
	for second := range 300 {
		if second%20 == 0 {
			place := second/20 + 1
			h.say(t, morning(), int64(place), text(strconv.Itoa(place), strconv.Itoa(place)))
		}
		if _, err := job.Step(t.Context(), morning(), h.clock.Now()); err == nil {
			began = append(began, h.clock.Now().Sub(start()))
		} else if !errors.Is(err, errIdle) {
			t.Fatal(err)
		}
		h.clock.Advance(time.Second)
	}
	// Assert: the oldest message waits exactly to the bound and no place is lost.
	if !slices.Equal(began, []time.Duration{maxWait, maxWait + 140*time.Second}) {
		t.Fatalf("began at %v", began)
	}
	if got := words(
		requests.seen[0].New,
	) + " | " + words(
		requests.seen[1].New,
	); got != "1 2 3 4 5 6 7 | 8 9 10 11 12 13 14" {
		t.Fatal(got)
	}
	// A full batch does not wait for the pause.
	full := usual()
	full.MaxEvents = 1
	if _, err := h.journal.Next(t.Context(), morning(), providerFirst, deliveries, full, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestOrderDuplicatesAndGaps(t *testing.T) {
	// Arrange: the second message is late, the third came twice.
	h := openHost(t, t.TempDir(), false)
	var requests echo
	job := h.worker(usual(), requests.extractor(h, morning()))
	h.say(t, morning(), 1, text("1", "one"))
	h.say(t, morning(), 3, text("3", "three"))
	h.clock.Advance(maxWait)
	h.say(t, morning(), 3, text("3", "three"))
	// Act and assert: the batch ends before the gap.
	if _, err := job.Step(t.Context(), morning(), h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := job.Step(t.Context(), morning(), h.clock.Now()); !errors.Is(err, errGap) {
		t.Fatalf("gap: %v", err)
	}
	h.at(t, morning(), 1)
	h.say(t, morning(), 2, text("2", "two"))
	if _, err := job.Step(t.Context(), morning(), h.clock.Now().Add(quiet)); err != nil {
		t.Fatal(err)
	}
	if len(requests.seen) != 2 || words(requests.seen[1].New) != "two three" {
		t.Fatalf("%+v", requests.seen)
	}
	// A delivery after processing changes nothing.
	h.say(t, morning(), 1, text("1", "one"))
	if _, err := job.Step(t.Context(), morning(), h.clock.Now().Add(maxWait)); !errors.Is(err, errIdle) {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		place int64
		event Text
	}{
		"other content":         {1, text("1", "ONE")},
		"same event, new place": {4, text("1", "one")},
		"other event, old place": {
			2, text("9", "nine"),
		},
	} {
		if err := h.journal.Append(
			t.Context(),
			morning(),
			c.place,
			c.event,
			start(),
		); !errors.Is(
			err,
			memy.ErrConflict,
		) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		s     Session
		place int64
		event Text
	}{
		"place":    {morning(), 0, text("5", "")},
		"id":       {morning(), 4, Text{Revision: "1"}},
		"revision": {morning(), 4, Text{ID: "5"}},
		"session":  {Session{Scope: morning().Scope}, 4, text("5", "")},
		"scope":    {Session{ID: "x"}, 4, text("5", "")},
	} {
		if err := h.journal.Append(t.Context(), c.s, c.place, c.event, start()); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, err := h.journal.Next(
		t.Context(),
		morning(),
		providerFirst,
		"",
		Window{},
		start(),
	); !errors.Is(
		err,
		memy.ErrInvalid,
	) {
		t.Fatal(err)
	}
}

func TestCorrectedEvent(t *testing.T) {
	// Arrange.
	h := openHost(t, t.TempDir(), false)
	var requests echo
	job := h.worker(usual(), requests.extractor(h, morning()))
	h.say(t, morning(), 1, text("1", "at five"))
	h.clock.Advance(quiet)
	old, err := h.journal.Next(t.Context(), morning(), providerFirst, deliveries, usual(), h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Act: the correction arrives while the batch is open.
	h.say(t, morning(), 2, Text{ID: "1", Revision: "2", Text: "at six"})
	h.clock.Advance(quiet)
	// Assert: the old request is not finished, the new one has only the last revision.
	if err = h.journal.Finish(t.Context(), old, nil); !errors.Is(err, errMoved) {
		t.Fatal(err)
	}
	ids, err := job.Step(t.Context(), morning(), h.clock.Now())
	if err != nil || len(ids) != 1 || words(requests.seen[0].New) != "at six" {
		t.Fatalf("%v %v %+v", ids, err, requests.seen)
	}
	h.at(t, morning(), 2)
	// A correction after processing is a new event.
	h.say(t, morning(), 3, Text{ID: "1", Revision: "3", Text: "at seven"})
	ids, err = job.Step(t.Context(), morning(), h.clock.Now().Add(quiet))
	if err != nil || len(ids) != 1 || words(requests.seen[1].New) != "at seven" {
		t.Fatalf("%v %v %+v", ids, err, requests.seen)
	}
}

const crashVariable = "EXTRACTION_CRASH"

// TestCrashHelper runs in a child process that stops without any cleanup.
func TestCrashHelper(t *testing.T) {
	directory, point, ok := strings.Cut(os.Getenv(crashVariable), "|")
	if !ok {
		t.Skip("only for the child process")
	}
	h := openHost(t, directory, true)
	h.say(t, morning(), 1, text("1", "one"))
	h.say(t, morning(), 2, text("2", "two"))
	h.clock.Advance(quiet)
	job := h.worker(usual(), func(ctx context.Context, in input) ([]suggestion, error) {
		found, err := new(echo).extractor(h, morning())(ctx, in)
		if point == "answered" {
			os.Exit(7)
		}
		return found, err
	})
	batch, err := job.Journal.Next(t.Context(), morning(), job.Provider, job.Purpose, job.Window, h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	ids, err := job.extract(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, "ids"), []byte(strings.Join(ids, " ")), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Exit(7)
}

// crash returns the directory left by a process that stopped at the point.
func crash(t *testing.T, point string) string {
	t.Helper()
	directory := t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashHelper$")
	child.Env = append(os.Environ(), crashVariable+"="+directory+"|"+point)
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("child: %v %s", err, output)
	}
	return directory
}

// reopen registers the sources again: they live in the memory of the example.
func reopen(t *testing.T, directory string) host {
	t.Helper()
	h := openHost(t, directory, true)
	for _, id := range []string{"1", "2"} {
		if err := h.sources.Put(morning().Scope, source(morning(), Key{id, "1"})); err != nil {
			t.Fatal(err)
		}
	}
	h.clock.Advance(quiet)
	h.at(t, morning(), 0)
	return h
}

func TestCrashAfterExtract(t *testing.T) {
	// Arrange.
	directory := crash(t, "saved")
	raw, err := os.ReadFile(filepath.Join(directory, "ids"))
	if err != nil {
		t.Fatal(err)
	}
	h := reopen(t, directory)
	var requests echo
	job := h.worker(usual(), requests.extractor(h, morning()))
	// Another provider version cannot take over the operation.
	other := job
	other.Provider = "scripted/v2"
	if _, err = other.Step(t.Context(), morning(), h.clock.Now()); !errors.Is(err, memy.ErrConflict) {
		t.Fatalf("other provider: %v", err)
	}
	batch, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	// The same operation with other content or provider is refused by memy itself.
	changed := batch
	changed.Input.New = slices.Clone(batch.Input.New)
	changed.Input.New[0].Value.Text = "ONE"
	if _, err = job.extract(t.Context(), changed); !errors.Is(err, memy.ErrConflict) {
		t.Fatalf("other content: %v", err)
	}
	changed = batch
	changed.Job.ProviderVersion = "scripted/v2"
	if _, err = job.extract(t.Context(), changed); !errors.Is(err, memy.ErrConflict) {
		t.Fatalf("other provider in memy: %v", err)
	}
	h.at(t, morning(), 0)
	// Act: several workers repeat the batch after the restart.
	const workers = 8
	results, failures := make([][]string, workers), make([]error, workers)
	var group sync.WaitGroup
	for i := range workers {
		group.Go(func() {
			if results[i], failures[i] = job.extract(t.Context(), batch); failures[i] == nil {
				failures[i] = h.journal.Finish(t.Context(), batch, results[i])
			}
		})
	}
	group.Wait()
	// Assert.
	winners := 0
	for i, err := range failures {
		if strings.Join(results[i], " ") != string(raw) {
			t.Fatalf("IDs %v, want %s", results[i], raw)
		}
		if err == nil {
			winners++
		} else if !errors.Is(err, errMoved) {
			t.Fatal(err)
		}
	}
	if winners != 1 || len(requests.seen) != 0 {
		t.Fatalf("winners %d, calls %d", winners, len(requests.seen))
	}
	h.at(t, morning(), 2)
	saved, err := h.journal.Proposals(t.Context(), morning())
	if err != nil || strings.Join(saved, " ") != string(raw) {
		t.Fatalf("%v %v", saved, err)
	}
}

func TestCrashAfterAnswer(t *testing.T) {
	// Arrange: the child got the answer once and saved nothing.
	h := reopen(t, crash(t, "answered"))
	var requests echo
	// Act.
	ids, err := h.worker(usual(), requests.extractor(h, morning())).Step(t.Context(), morning(), h.clock.Now())
	// Assert: the provider is asked for the second time, the facts are saved once.
	if err != nil || len(ids) != 2 || len(requests.seen) != 1 {
		t.Fatalf("%v %v calls %d", ids, err, len(requests.seen))
	}
	h.at(t, morning(), 2)
}

func TestConcurrentProviders(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange: both workers ask the provider before one of them saves.
		h.say(t, morning(), 1, text("1", "one"))
		h.clock.Advance(quiet)
		var requests echo
		var both sync.WaitGroup
		both.Add(2)
		job := h.worker(usual(), func(ctx context.Context, in input) ([]suggestion, error) {
			both.Done()
			both.Wait()
			return requests.extractor(h, morning())(ctx, in)
		})
		// Act.
		var results [2][]string
		var failures [2]error
		var group sync.WaitGroup
		for i := range 2 {
			group.Go(func() { results[i], failures[i] = job.Step(t.Context(), morning(), h.clock.Now()) })
		}
		group.Wait()
		// Assert: two calls are possible, two results are not.
		if (failures[0] == nil) == (failures[1] == nil) || !errors.Is(errors.Join(failures[:]...), errMoved) {
			t.Fatalf("%v", failures)
		}
		// The late worker gets the same ID or, after the end of the batch, none.
		first, second := results[0], results[1]
		if failures[0] != nil {
			first, second = second, first
		}
		if len(requests.seen) != 2 || len(first) != 1 || second != nil && !slices.Equal(first, second) {
			t.Fatalf("calls %d, results %v", len(requests.seen), results)
		}
		if saved, err := h.journal.Proposals(t.Context(), morning()); err != nil || !slices.Equal(saved, first) {
			t.Fatalf("%v %v", saved, err)
		}
		h.at(t, morning(), 1)
	})
}

// fixed adds a message after a pause and returns its open batch.
func (h host) fixed(t *testing.T, job Worker[Text, Wish, Place, string], place int64) Batch[Text] {
	t.Helper()
	h.say(t, morning(), place, text(strconv.FormatInt(place, 10), "fact"))
	h.clock.Advance(quiet)
	batch, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

// TestEmptyAnswerOfOneWorker lets the workers of one batch answer differently.
func TestEmptyAnswerOfOneWorker(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		silent := h.worker(usual(), func(context.Context, input) ([]suggestion, error) { return nil, nil })
		facts := h.worker(usual(), new(echo).extractor(h, morning()))
		// The facts are saved while the other worker waits for its empty answer.
		var saved []string
		late := h.worker(usual(), func(context.Context, input) ([]suggestion, error) {
			batch, err := h.journal.Next(t.Context(), morning(), facts.Provider, facts.Purpose, usual(), h.clock.Now())
			if err == nil {
				saved, err = facts.extract(t.Context(), batch)
			}
			return nil, err
		})
		h.fixed(t, facts, 1)
		ids, err := late.Step(t.Context(), morning(), h.clock.Now())
		if err != nil || len(ids) != 1 || !slices.Equal(ids, saved) {
			t.Fatalf("saved %v, finished %v %v", saved, ids, err)
		}
		// The facts are announced, but not saved yet.
		batch := h.fixed(t, facts, 2)
		if err = h.journal.claim(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
		if _, err = silent.Step(t.Context(), morning(), h.clock.Now()); !errors.Is(err, errMoved) {
			t.Fatalf("empty answer after the claim: %v", err)
		}
		h.at(t, morning(), 1)
		more, err := facts.Step(t.Context(), morning(), h.clock.Now())
		if err != nil || len(more) != 1 {
			t.Fatalf("%v %v", more, err)
		}
		// The empty answer wins, so the late facts are not saved at all.
		batch = h.fixed(t, facts, 3)
		if _, err = silent.Step(t.Context(), morning(), h.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err = facts.extract(t.Context(), batch); !errors.Is(err, errMoved) {
			t.Fatalf("facts after the empty answer: %v", err)
		}
		h.at(t, morning(), 3)
		all, err := h.journal.Proposals(t.Context(), morning())
		if err != nil || !slices.Equal(all, []string{ids[0], more[0]}) {
			t.Fatalf("%v %v", all, err)
		}
	})
}

func TestRightsLostWithoutNewEvents(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange: the only event is withdrawn, so the provider has nothing to read.
		h.say(t, morning(), 1, text("1", "hello"))
		h.clock.Advance(quiet)
		if err := h.journal.Withdraw(t.Context(), morning(), "1"); err != nil {
			t.Fatal(err)
		}
		var requests echo
		job := h.worker(usual(), requests.extractor(h, morning()))
		h.policy.Grant(operator, morning().Scope, "rights/v2", memy.ActionRead)
		// Act and assert.
		if _, err := job.Step(t.Context(), morning(), h.clock.Now()); !errors.Is(err, memy.ErrUnauthorized) {
			t.Fatal(err)
		}
		h.at(t, morning(), 0)
		h.allow(morning().Scope)
		if ids, err := job.Step(t.Context(), morning(), h.clock.Now()); err != nil || len(ids) != 0 {
			t.Fatalf("%v %v", ids, err)
		}
		h.at(t, morning(), 1)
		if len(requests.seen) != 0 {
			t.Fatalf("calls %d", len(requests.seen))
		}
	})
}

func TestRightsLostBeforeEmptyAnswer(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange.
		h.say(t, morning(), 1, text("1", "hello"))
		h.clock.Advance(quiet)
		calls := 0
		job := h.worker(usual(), func(context.Context, input) ([]suggestion, error) {
			calls++
			h.policy.Grant(operator, morning().Scope, "rights/v2", memy.ActionRead)
			return nil, nil
		})
		// Act.
		_, err := job.Step(t.Context(), morning(), h.clock.Now())
		// Assert.
		if !errors.Is(err, memy.ErrUnauthorized) || calls != 1 {
			t.Fatalf("%v calls %d", err, calls)
		}
		h.at(t, morning(), 0)
	})
}

func TestWithdrawnTextLeavesTheFile(t *testing.T) {
	// Arrange: the text takes several pages of the file.
	path := filepath.Join(t.TempDir(), "journal.db")
	journal, err := OpenJournal(t.Context(), path, identify)
	if err != nil {
		t.Fatal(err)
	}
	const marker = "withdrawn-marker"
	if err = journal.Append(t.Context(), morning(), 1, text("1", strings.Repeat(marker, 2000)), start()); err != nil {
		t.Fatal(err)
	}
	// Act.
	if err = errors.Join(journal.Withdraw(t.Context(), morning(), "1"), journal.Close()); err != nil {
		t.Fatal(err)
	}
	// Assert.
	files, err := filepath.Glob(path + "*")
	if err != nil || len(files) != 1 {
		t.Fatalf("%v %v", files, err)
	}
	if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), marker) {
		t.Fatalf("the text is still in the file, %v", err)
	}
}

func (h host) forget(t *testing.T, id string) {
	t.Helper()
	request := memy.ForgetRequest{
		OperationID: "forget-" + id, Selector: memy.Selector{Kind: memy.SelectSource, ID: id},
		Reason: "the client asked", PolicyVersion: "deletion/v1", Limit: 16, MaxBytes: 64 << 20,
	}
	for range 100 {
		receipt, err := h.engine.Forget(t.Context(), operator, morning().Scope, deliveries, request)
		if err != nil {
			t.Fatal(err)
		}
		if receipt.State == memy.PurgeComplete {
			return
		}
	}
	t.Fatal("the cleanup did not finish")
}

func (h host) withdraw(t *testing.T, s Session, id string) {
	t.Helper()
	if err := h.journal.Withdraw(t.Context(), s, id); err != nil {
		t.Fatal(err)
	}
	h.sources.Remove(s.Scope, s.SourceID(id))
	h.forget(t, s.SourceID(id))
}

type change struct {
	name           string
	apply          func(*testing.T, host)
	during, before error
}

// TestChangeAroundExtract changes the host during the call of the provider and
// between the saved extraction and its repetition.
func TestChangeAroundExtract(t *testing.T) {
	for _, c := range []change{
		{"rights", func(_ *testing.T, h host) {
			h.policy.Grant(operator, morning().Scope, "rights/v2", memy.ActionRead)
		}, memy.ErrUnauthorized, memy.ErrUnauthorized},
		{"source", func(_ *testing.T, h host) {
			h.sources.Remove(morning().Scope, morning().SourceID("1"))
		}, memy.ErrSourceUnavailable, nil},
		{"expiry", func(_ *testing.T, h host) { h.clock.Advance(time.Hour) }, memy.ErrStaleInput, nil},
		{"forget", func(t *testing.T, h host) { h.withdraw(t, morning(), "1") }, errMoved, memy.ErrRevoked},
	} {
		t.Run(c.name+" during", func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) { h.interrupted(t, c, true) })
		})
		t.Run(c.name+" before repetition", func(t *testing.T) {
			eachStore(t, func(t *testing.T, h host) { h.interrupted(t, c, false) })
		})
	}
}

func (h host) interrupted(t *testing.T, c change, during bool) {
	t.Helper()
	// Arrange.
	h.say(t, morning(), 1, text("1", "secret"))
	h.say(t, morning(), 2, text("2", "kept"))
	h.clock.Advance(quiet)
	calls, want := 0, c.during
	job := h.worker(usual(), func(_ context.Context, in input) ([]suggestion, error) {
		calls++
		var found []suggestion
		for _, m := range in.New {
			one := h.wish(morning(), Wish{Topic: m.Key.ID, Value: m.Value.Text}, m.Key)
			one.ExpiresAt = start().Add(time.Minute)
			found = append(found, one)
		}
		if during && calls == 1 {
			c.apply(t, h)
		}
		return found, nil
	})
	batch, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !during {
		if _, err = job.extract(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
		c.apply(t, h)
		want = c.before
	}
	// Act.
	ids, err := job.extract(t.Context(), batch)
	// Assert.
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("error %v, want %v, calls %d", err, want, calls)
	}
	h.at(t, morning(), 0)
	if want == nil {
		h.refused(t, ids[0], c.during)
	}
	if c.name != "forget" {
		return
	}
	// The old batch is gone and the new one has no forgotten text.
	if err = h.journal.Finish(t.Context(), batch, nil); !errors.Is(err, errMoved) {
		t.Fatal(err)
	}
	h.clock.Set(start().Add(quiet))
	h.withdrawnTwice(t, job)
	ids, err = job.Step(t.Context(), morning(), h.clock.Now())
	if err != nil || len(ids) != 1 || calls != 2 {
		t.Fatalf("%v %v calls %d", ids, err, calls)
	}
	p, err := h.engine.Proposal(t.Context(), operator, morning().Scope, ids[0], deliveries)
	if err != nil || p.Suggestion.Payload.Value != "kept" {
		t.Fatalf("%+v %v", p, err)
	}
	h.at(t, morning(), 2)
}

// withdrawnTwice confirms that a repeated Withdraw keeps the new batch.
func (h host) withdrawnTwice(t *testing.T, job Worker[Text, Wish, Place, string]) {
	t.Helper()
	next := func() string {
		batch, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return batch.Job.OperationID
	}
	before := next()
	if err := h.journal.Withdraw(t.Context(), morning(), "1"); err != nil {
		t.Fatal(err)
	}
	if after := next(); after != before {
		t.Fatal("the batch without the text was released")
	}
}

// refused confirms that a repeated answer gives no way to a record.
func (h host) refused(t *testing.T, id string, want error) {
	t.Helper()
	p, err := h.engine.Proposal(t.Context(), operator, morning().Scope, id, deliveries)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.engine.Accept(
		t.Context(), operator, morning().Scope, p.ID, p.Digest, p.Revision, deliveries); !errors.Is(err, want) {
		t.Fatalf("accept: %v, want %v", err, want)
	}
}

func TestRepetitionAfterSweep(t *testing.T) {
	eachStore(t, func(t *testing.T, h host) {
		// Arrange: the extraction is saved, then its proposal expires.
		h.say(t, morning(), 1, text("1", "one"))
		h.clock.Advance(quiet)
		calls := 0
		job := h.worker(usual(), func(_ context.Context, in input) ([]suggestion, error) {
			calls++
			one := h.wish(morning(), Wish{Topic: "1"}, in.New[0].Key)
			one.ExpiresAt = start().Add(time.Minute)
			return []suggestion{one}, nil
		})
		batch, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = job.extract(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(time.Hour)
		request := memy.SweepRequest{OperationID: "sweep", Limit: 16, MaxBytes: 64 << 20}
		for range 100 {
			result, failure := h.engine.Sweep(t.Context(), operator, morning().Scope, deliveries, request)
			if failure != nil {
				t.Fatal(failure)
			}
			if result.Complete {
				break
			}
		}
		// Act.
		_, err = job.extract(t.Context(), batch)
		// Assert.
		if !errors.Is(err, memy.ErrRevoked) || calls != 1 {
			t.Fatalf("%v calls %d", err, calls)
		}
		h.at(t, morning(), 0)
	})
}

func TestCanceledCallKeepsPosition(t *testing.T) {
	// Arrange: the provider ignores the cancellation and returns an answer.
	for _, answer := range []int{0, 1} {
		h := openHost(t, t.TempDir(), false)
		h.say(t, morning(), 1, text("1", "one"))
		h.clock.Advance(quiet)
		ctx, cancel := context.WithCancel(t.Context())
		job := h.worker(usual(), func(_ context.Context, in input) ([]suggestion, error) {
			cancel()
			return []suggestion{h.wish(morning(), Wish{Topic: "1"}, in.New[0].Key)}[:answer], nil
		})
		// Act.
		_, err := job.Step(ctx, morning(), h.clock.Now())
		// Assert.
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		h.at(t, morning(), 0)
		if ids, err := h.worker(usual(), new(echo).extractor(h, morning())).
			Step(t.Context(), morning(), h.clock.Now()); err != nil ||
			len(ids) != 1 {
			t.Fatalf("after the cancellation: %v %v", ids, err)
		}
	}
}

func TestProviderSources(t *testing.T) {
	evening := Session{Scope: morning().Scope, ID: "evening"}
	for name, c := range map[string]struct {
		sources []memy.Source[Place]
		want    error
		saved   int
	}{
		"new":           {[]memy.Source[Place]{source(morning(), Key{"2", "1"})}, nil, 1},
		"new and old":   {[]memy.Source[Place]{source(morning(), Key{"1", "1"}), source(morning(), Key{"2", "1"})}, nil, 1},
		"only old":      {[]memy.Source[Place]{source(morning(), Key{"1", "1"})}, nil, 0},
		"other session": {[]memy.Source[Place]{source(evening, Key{"2", "1"})}, errForeign, 0},
		"old revision":  {[]memy.Source[Place]{source(morning(), Key{"2", "0"})}, errForeign, 0},
		"later event":   {[]memy.Source[Place]{source(morning(), Key{"2", "1"}), source(morning(), Key{"3", "1"})}, errForeign, 0},
		"no sources":    {nil, memy.ErrMissingEvidence, 0},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			h := openHost(t, t.TempDir(), false)
			h.say(t, evening, 1, text("2", "other"))
			h.say(t, morning(), 1, text("1", "one"))
			h.clock.Advance(quiet)
			w := usual()
			w.Earlier = 1
			if _, err := h.worker(w, new(echo).extractor(h, morning())).
				Step(t.Context(), morning(), h.clock.Now()); err != nil {
				t.Fatal(err)
			}
			h.say(t, morning(), 2, text("2", "two"))
			h.clock.Advance(quiet)
			calls := 0
			job := h.worker(w, func(context.Context, input) ([]suggestion, error) {
				calls++
				// The third message exists, but it is not in the request.
				h.say(t, morning(), 3, text("3", "three"))
				s := h.wish(morning(), Wish{Topic: "x"})
				s.Sources = c.sources
				return []suggestion{s}, nil
			})
			// Act.
			ids, err := job.Step(t.Context(), morning(), h.clock.Now())
			// Assert.
			if !errors.Is(err, c.want) || len(ids) != c.saved || calls != 1 {
				t.Fatalf("%v %v calls %d", ids, err, calls)
			}
			if c.want != nil {
				h.at(t, morning(), 1)
			} else {
				h.at(t, morning(), 2)
			}
		})
	}
}

func TestDecisionsOfTheApplication(t *testing.T) {
	// Arrange.
	h := openHost(t, t.TempDir(), false)
	h.say(t, morning(), 1, text("1", "hello"))
	h.clock.Advance(quiet)
	silent := h.worker(usual(), func(context.Context, input) ([]suggestion, error) { return nil, nil })
	// Act and assert: small talk without facts does not stop the dialogue.
	if ids, err := silent.Step(t.Context(), morning(), h.clock.Now()); err != nil || len(ids) != 0 {
		t.Fatalf("%v %v", ids, err)
	}
	h.at(t, morning(), 1)
	// A new provider version takes the batch only after an explicit release.
	h.say(t, morning(), 2, text("2", "two"))
	h.clock.Advance(quiet)
	first, err := h.journal.Next(t.Context(), morning(), providerFirst, deliveries, usual(), h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range [][2]string{{"scripted/v2", deliveries}, {providerFirst, "billing"}} {
		if _, err = h.journal.Next(
			t.Context(), morning(), other[0], other[1], usual(), h.clock.Now()); !errors.Is(err, memy.ErrConflict) {
			t.Fatalf("%v: %v", other, err)
		}
	}
	if err = h.journal.Release(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	job := h.worker(usual(), new(echo).extractor(h, morning()))
	job.Provider = "scripted/v2"
	second, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
	if err != nil || second.Job.OperationID == first.Job.OperationID {
		t.Fatalf("%+v %v", second.Job, err)
	}
	ids, err := job.Step(t.Context(), morning(), h.clock.Now())
	if err != nil || len(ids) != 1 {
		t.Fatalf("%v %v", ids, err)
	}
	// A finished batch approved nothing.
	p, err := h.engine.Proposal(t.Context(), operator, morning().Scope, ids[0], deliveries)
	if err != nil || p.State != memy.Proposed {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err = h.engine.Get(
		t.Context(),
		operator,
		morning().Scope,
		"wish",
		memy.ReadOptions{Purpose: deliveries},
	); !errors.Is(
		err,
		memy.ErrNotFound,
	) {
		t.Fatal(err)
	}
	acceptance, err := h.engine.Accept(t.Context(), operator, morning().Scope, p.ID, p.Digest, p.Revision, deliveries)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.engine.Commit(t.Context(), operator, morning().Scope, deliveries, memy.CommitRequest{
		OperationID: "commit", ProposalID: p.ID, Acceptance: acceptance, RecordID: "wish",
		Reconcile: memy.Reconciliation{Mode: memy.Append, PolicyVersion: "review/v1", Basis: "a new wish"},
	}); err != nil {
		t.Fatal(err)
	}
	// The application can also give up a batch that never succeeds.
	h.say(t, morning(), 3, text("3", "three"))
	h.clock.Advance(quiet)
	third, err := h.journal.Next(t.Context(), morning(), job.Provider, job.Purpose, usual(), h.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = h.journal.Finish(t.Context(), third, nil); err != nil {
		t.Fatal(err)
	}
	h.at(t, morning(), 3)
}

func TestWithdrawnEvents(t *testing.T) {
	// Arrange: one event is withdrawn before it arrives, one while it waits.
	h := openHost(t, t.TempDir(), false)
	if err := h.journal.Withdraw(t.Context(), morning(), "1"); err != nil {
		t.Fatal(err)
	}
	h.say(t, morning(), 1, text("1", "secret-one"))
	h.say(t, morning(), 2, text("2", "secret-two"))
	h.clock.Advance(quiet)
	if err := h.journal.Withdraw(t.Context(), morning(), "2"); err != nil {
		t.Fatal(err)
	}
	var requests echo
	// Act.
	ids, err := h.worker(usual(), requests.extractor(h, morning())).Step(t.Context(), morning(), h.clock.Now())
	// Assert: their places are passed without a call and a late delivery stores nothing.
	if err != nil || len(ids) != 0 || len(requests.seen) != 0 {
		t.Fatalf("%v %v %+v", ids, err, requests.seen)
	}
	h.say(t, morning(), 2, text("2", "secret-two"))
	h.at(t, morning(), 2)
	var left int
	if err = h.journal.db.QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM events WHERE body IS NOT NULL OR digest<>''").Scan(&left); err != nil || left != 0 {
		t.Fatalf("contents left: %d %v", left, err)
	}
}

func TestComparison(t *testing.T) {
	// Act.
	results := make(map[string]result)
	for i, m := range modes() {
		r, err := measure(t.Context(), t.TempDir(), i, m)
		if err != nil {
			t.Fatal(err)
		}
		results[m.name] = r
	}
	// Assert the numbers that the README and its decision quote.
	want := map[string]result{
		"whole dialogue after a pause": {
			calls:     12,
			bytes:     2354,
			repeated:  1677,
			longest:   maxWait,
			found:     7,
			suggested: 22,
			saved:     9,
		},
		"each event": {
			calls:         50,
			bytes:         677,
			found:         2,
			missing:       3,
			withoutExcept: 2,
			suggested:     5,
			saved:         5,
		},
		"new events after a pause": {
			calls:         12,
			bytes:         677,
			longest:       maxWait,
			found:         4,
			missing:       2,
			withoutExcept: 1,
			suggested:     6,
			saved:         6,
		},
		"the same with 3 earlier events": {
			calls:     12,
			bytes:     1099,
			repeated:  422,
			longest:   maxWait,
			found:     6,
			missing:   1,
			suggested: 14,
			saved:     8,
		},
		"the same with 10 earlier events": {
			calls:     12,
			bytes:     1591,
			repeated:  914,
			longest:   maxWait,
			found:     6,
			missing:   1,
			suggested: 18,
			saved:     8,
		},
	}
	for name, w := range want {
		w.name = name
		if results[name] != w {
			t.Errorf("%s:\n got %+v\nwant %+v", name, results[name], w)
		}
	}
}
