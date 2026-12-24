package main

import (
	"encoding/json"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"
)

// simulated is a random history of records that are all erased at the end.
type simulated struct {
	inputs  map[string][]string // Record of each input by revision.
	seen    map[string][]sighting
	count   map[string]uint64
	end     time.Time
	records []string
}

type simulatedRevision struct {
	id     string
	inputs []int
	ended  bool
}

func simulate(r *rand.Rand) simulated {
	h := simulated{
		inputs: map[string][]string{}, seen: map[string][]sighting{}, count: map[string]uint64{},
		end: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), records: nil,
	}
	w := writes{all: nil, head: map[string]int{}}
	for range 4 + r.IntN(34) {
		h.end = h.end.Add(time.Duration(1 + r.IntN(2)*r.IntN(50)))
		id := string(rune('a' + r.IntN(7)))
		if n, found := w.head[id]; found && r.IntN(3) == 0 {
			// A survivor compared itself with the revision or ended it.
			ends := !w.all[n].ended && r.IntN(2) == 0
			w.all[n].ended = w.all[n].ended || ends
			h.see(id, false, ends)
			continue
		}
		next := simulatedRevision{id: id, inputs: nil, ended: r.IntN(8) == 0}
		for _, input := range h.records {
			if n := w.head[input]; input != id && r.IntN(3) == 0 && w.active(n) && !w.uses(n, id) {
				next.inputs = append(next.inputs, n)
			}
		}
		if h.count[id]++; h.count[id] == 1 {
			h.records = append(h.records, id)
		}
		k := id + "/" + paddedRevision(h.count[id])
		for _, n := range next.inputs {
			h.inputs[k] = append(h.inputs[k], w.all[n].id)
		}
		w.all = append(w.all, next)
		w.head[id] = len(w.all) - 1
		if next.ended || r.IntN(4) == 0 {
			h.see(id, true, next.ended)
		}
	}
	h.end = h.end.Add(1)
	return h
}

// writes holds what the engine knows while a history is made.
type writes struct {
	all  []simulatedRevision
	head map[string]int
}

func (w *writes) active(n int) bool {
	r := w.all[n]
	return !r.ended && w.head[r.id] == n &&
		!slices.ContainsFunc(r.inputs, func(input int) bool { return !w.active(input) })
}

func (w *writes) uses(n int, id string) bool {
	r := w.all[n]
	return r.id == id || slices.ContainsFunc(r.inputs, func(input int) bool { return w.uses(input, id) })
}

func (h *simulated) see(id string, created, ended bool) {
	h.seen[id] = append(h.seen[id], sighting{
		at: h.end, epoch: 0, revision: h.count[id], created: created, closed: false, ended: ended, state: "",
	})
}

func (h *simulated) settle() bool {
	i := &inventory{docs: map[string]object{}, input: map[string]*row{}}
	l := i.timeline()
	l.sightings = h.seen
	at := h.end.Format(time.RFC3339Nano)
	for id, n := range h.count {
		i.docs["head/"+id] = object{"kind": kindRecord, "data": object{
			"id": id, "state": stateRevoked,
			"revision": json.Number(strconv.FormatUint(n+1, 10)), fieldRecordedAt: at,
		}}
		l.retired[id] = at
		for j := uint64(1); j <= n; j++ {
			k := id + "/" + paddedRevision(j)
			i.input["record/"+k] = &row{}
			for _, input := range h.inputs[k] {
				l.inputs[k] = append(l.inputs[k], edge{relation: fieldLineage, match: input})
				l.dependents[fieldLineage+"/"+input] = append(l.dependents[fieldLineage+"/"+input], id)
			}
		}
	}
	return i.settle(l)
}

// Every possible history is accepted, and a changed link always gets the same
// answer.
func TestBoundsOfRandomHistories(t *testing.T) {
	t.Parallel()
	// Some of these seeds had two answers before the bounds were narrowed fully.
	const part = 100
	for first := uint64(27000); first < 27600; first += part {
		t.Run(strconv.FormatUint(first, 10), func(t *testing.T) {
			t.Parallel()
			for seed := first; seed < first+part; seed++ {
				requireStableBounds(t, seed)
			}
		})
	}
}

func requireStableBounds(t *testing.T, seed uint64) {
	t.Helper()
	// Arrange
	r := rand.New(rand.NewPCG(seed, 1))
	h := simulate(r)

	// Act and assert
	if !h.settle() {
		t.Fatalf("history %d is refused", seed)
	}
	links := slices.Sorted(maps.Keys(h.inputs))
	if len(links) == 0 {
		return
	}
	for range 4 {
		k := links[r.IntN(len(links))]
		if input := h.records[r.IntN(len(h.records))]; input != k[:1] && !slices.Contains(h.inputs[k], input) {
			h.inputs[k][r.IntN(len(h.inputs[k]))] = input
		}
		want := h.settle()
		for range 2 {
			if h.settle() != want {
				t.Fatalf("changed history %d has two answers", seed)
			}
		}
	}
}
