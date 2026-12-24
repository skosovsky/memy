package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/store/memory"
)

const (
	quiet   = 30 * time.Second
	maxWait = 2 * time.Minute
	tick    = 5 * time.Second
	limit   = 64
)

// said is one message of the labelled set.
type said struct {
	at   time.Duration
	text Text
}

// fact is the expected knowledge. It is readable only when all messages of
// needs are visible. The exception can be written in another message.
type fact struct {
	wish      Wish
	needs     []string
	exception string
}

type dialogue struct {
	session Session
	said    []said
	facts   []fact
}

func text(id, words string) Text { return Text{ID: id, Revision: "1", Text: words} }

func client(subject string) memy.Scope {
	return memy.Scope{Tenant: "delivery", Namespace: "wishes", Subject: subject}
}

// labelled is a small synthetic set written before the measurement.
func labelled() []dialogue {
	const minute = time.Minute
	short := dialogue{session: Session{Scope: client("client-1"), ID: "morning"}, said: []said{
		{0, text("1", "Please deliver after 18:00")},
		{20 * time.Second, text("2", "but not on Friday")},
		{40 * time.Second, text("3", "thanks")},
		{10 * minute, text("4", "Leave parcels at the door")},
		{20 * minute, text("5", "On second thought, no. Hand them to me")},
		{30 * minute, text("6", "Call before delivery")},
		{35 * minute, text("7", "except on weekends")},
	}, facts: []fact{
		{Wish{"time", "after 18:00", "Friday"}, []string{"1"}, "2"},
		{Wish{"parcels", "at the door", ""}, []string{"4"}, ""},
		{Wish{"parcels", "in person", ""}, []string{"4", "5"}, ""},
		{Wish{"call", "before delivery", "weekends"}, []string{"6"}, "7"},
	}}
	same := dialogue{session: Session{Scope: client("client-1"), ID: "evening"}, said: []said{
		{5 * time.Second, text("1", "The entrance is from the yard")},
		{25 * time.Second, text("2", "code 12")},
		{45 * time.Second, text("3", "third floor")},
	}, facts: []fact{
		{Wish{"entrance", "from the yard, code 12", ""}, []string{"1", "2"}, ""},
		{Wish{"floor", "3", ""}, []string{"3"}, ""},
	}}
	flow := dialogue{session: Session{Scope: client("client-2"), ID: "morning"}}
	for i := range 40 {
		id := strconv.Itoa(i + 1)
		flow.said = append(flow.said, said{time.Duration(i) * 20 * time.Second, text(id, "message "+id)})
	}
	flow.said[2].text.Text = "I have two addresses: the office and the summer house"
	flow.said[17].text.Text = "Bring documents to the office"
	flow.said[33].text.Text = "Furniture goes to the second address"
	flow.facts = []fact{
		{Wish{"documents", "to the office", ""}, []string{"18"}, ""},
		{Wish{"furniture", "to the summer house", ""}, []string{"3", "34"}, ""},
	}
	return []dialogue{short, same, flow}
}

// result is one line of the comparison.
type result struct {
	name                            string
	calls, bytes, repeated          int
	longest                         time.Duration
	found, missing, withoutExcept   int
	suggested, saved, foreignScopes int
}

type mode struct {
	name   string
	window Window
}

func modes() []mode {
	return []mode{
		{"whole dialogue after a pause", Window{quiet, maxWait, limit, limit}},
		{"each event", Window{0, maxWait, 1, 0}},
		{"new events after a pause", Window{quiet, maxWait, limit, 0}},
		{"the same with 3 earlier events", Window{quiet, maxWait, limit, 3}},
		{"the same with 10 earlier events", Window{quiet, maxWait, limit, 10}},
	}
}

// read plays the provider. It returns every fact that the visible messages show.
func (h host) read(d dialogue, in input) []suggestion {
	visible := make(map[string]Key)
	for _, m := range append(append([]Message[Text]{}, in.Earlier...), in.New...) {
		visible[m.Key.ID] = m.Key
	}
	var found []suggestion
	for _, f := range d.facts {
		keys := make([]Key, 0, len(f.needs)+1)
		for _, id := range f.needs {
			if key, ok := visible[id]; ok {
				keys = append(keys, key)
			}
		}
		if len(keys) != len(f.needs) {
			continue
		}
		wish := f.wish
		if key, ok := visible[f.exception]; ok {
			keys = append(keys, key)
		} else {
			wish.Except = ""
		}
		found = append(found, h.wish(d.session, wish, keys...))
	}
	return found
}

func measure(ctx context.Context, directory string, index int, m mode) (result, error) {
	start := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	r := result{name: m.name}
	journal, err := OpenJournal(ctx, filepath.Join(directory, fmt.Sprintf("journal-%d.db", index)), identify)
	if err != nil {
		return r, err
	}
	store := memory.New()
	h, err := newHost(store, journal, start)
	if err == nil {
		for _, d := range labelled() {
			h.allow(d.session.Scope)
			if err = h.play(ctx, d, m.window, start, &r); err != nil {
				break
			}
		}
	}
	return r, errors.Join(err, store.Close(), journal.Close())
}

// play moves the clock through one dialogue and calls the worker at every tick.
func (h host) play(ctx context.Context, d dialogue, w Window, start time.Time, r *result) error {
	arrived := make(map[string]time.Time)
	job := h.worker(w, func(_ context.Context, in input) ([]suggestion, error) {
		r.calls++
		for _, m := range in.Earlier {
			r.repeated += len(m.Value.Text)
			r.bytes += len(m.Value.Text)
		}
		for _, m := range in.New {
			r.bytes += len(m.Value.Text)
			r.longest = max(r.longest, h.clock.Now().Sub(arrived[m.Key.ID]))
		}
		found := h.read(d, in)
		r.suggested += len(found)
		return found, nil
	})
	next := 0
	end := d.said[len(d.said)-1].at + maxWait
	for now := time.Duration(0); now <= end; now += tick {
		h.clock.Set(start.Add(now))
		for ; next < len(d.said) && d.said[next].at <= now; next++ {
			event := d.said[next].text
			arrived[event.ID] = h.clock.Now()
			if err := h.sources.Put(d.session.Scope, source(d.session, identify(event))); err != nil {
				return err
			}
			if err := h.journal.Append(ctx, d.session, int64(next+1), event, h.clock.Now()); err != nil {
				return err
			}
		}
		if _, err := job.Step(ctx, d.session, h.clock.Now()); err != nil && !errors.Is(err, errIdle) {
			return err
		}
	}
	return h.score(ctx, d, r)
}

// score compares the last saved proposal of every topic with the last fact.
func (h host) score(ctx context.Context, d dialogue, r *result) error {
	ids, err := h.journal.Proposals(ctx, d.session)
	if err != nil {
		return err
	}
	last := make(map[string]Wish)
	for _, id := range ids {
		proposal, err := h.engine.Proposal(ctx, operator, d.session.Scope, id, deliveries)
		if err != nil {
			return err
		}
		r.saved++
		for _, s := range proposal.Suggestion.Sources {
			if s.Reference.Session != d.session.ID {
				r.foreignScopes++
			}
		}
		last[proposal.Suggestion.Payload.Topic] = proposal.Suggestion.Payload
	}
	expected := make(map[string]Wish)
	for _, f := range d.facts {
		expected[f.wish.Topic] = f.wish
	}
	for topic, wish := range expected {
		switch got := last[topic]; {
		case got == wish:
			r.found++
		case got.Value == wish.Value:
			r.withoutExcept++
		default:
			r.missing++
		}
	}
	return nil
}
