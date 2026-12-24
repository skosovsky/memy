package main

import (
	"container/heap"
	"time"
)

// precedence knows what surely comes before what. Every erased revision has a
// start, when it was stored, and an end, when it was no longer active. It ends
// before the next revision starts. A revision starts after its inputs and ends
// before they do.
type precedence struct {
	l *timeline
	// Number of the first revision of each record.
	first map[string]int
	// The only possible inputs of each revision, and the reverse.
	inputs, users [][]int
	records       []string
}

func erasedRevision(n int) string { return paddedRevision(uint64(max(n, 0)) + 1) }

func (l *timeline) precedence() *precedence {
	g := &precedence{l: l, first: map[string]int{}, inputs: nil, users: nil, records: nil}
	for id := range l.retired {
		g.first[id] = len(g.records)
		for range l.spans[id] {
			g.records = append(g.records, id)
		}
	}
	g.inputs, g.users = make([][]int, len(g.records)), make([][]int, len(g.records))
	for k, id := range g.records {
		for _, open := range l.alternatives(id, k-g.first[id]) {
			if len(open) == 1 {
				u := g.first[open[0].id] + open[0].n
				g.inputs[k] = append(g.inputs[k], u)
				g.users[u] = append(g.users[u], k)
			}
		}
	}
	return g
}

// next returns the following revision of the same record.
func (g *precedence) next(k int) (int, bool) {
	return k + 1, k+1 < len(g.records) && g.records[k+1] == g.records[k]
}

// instant is the start or the end of a revision.
type instant struct {
	k   int
	end bool
}

// around lists what surely comes before an instant, or after it.
func (g *precedence) around(m instant, before bool) map[instant]bool {
	all := map[instant]bool{}
	queue := []instant{m}
	for len(queue) > 0 {
		m = queue[0]
		queue = queue[1:]
		if all[m] {
			continue
		}
		all[m] = true
		if before {
			queue = g.earlier(queue, m)
		} else {
			queue = g.later(queue, m)
		}
	}
	return all
}

func (g *precedence) earlier(queue []instant, m instant) []instant {
	if m.end {
		queue = append(queue, instant{k: m.k, end: false})
		for _, user := range g.users[m.k] {
			queue = append(queue, instant{k: user, end: true})
		}
		return queue
	}
	if m.k > g.first[g.records[m.k]] {
		queue = append(queue, instant{k: m.k - 1, end: true})
	}
	for _, input := range g.inputs[m.k] {
		queue = append(queue, instant{k: input, end: false})
	}
	return queue
}

func (g *precedence) later(queue []instant, m instant) []instant {
	if m.end {
		if next, found := g.next(m.k); found {
			queue = append(queue, instant{k: next, end: false})
		}
		for _, input := range g.inputs[m.k] {
			queue = append(queue, instant{k: input, end: true})
		}
		return queue
	}
	queue = append(queue, instant{k: m.k, end: true})
	for _, user := range g.users[m.k] {
		queue = append(queue, instant{k: user, end: false})
	}
	return queue
}

// late lists the possible inputs of a revision that surely started after it or
// ended before it did. With such an input the order would be a circle.
func (g *precedence) late(id string, n int) []erased {
	var before, after map[instant]bool
	var all []erased
	for _, open := range g.l.alternatives(id, n) {
		if len(open) < 2 {
			continue
		}
		if before == nil {
			m := instant{k: g.first[id] + n, end: false}
			after = g.around(m, false)
			m.end = true
			before = g.around(m, true)
		}
		for _, u := range open {
			k := g.first[u.id] + u.n
			if before[instant{k: k, end: true}] || after[instant{k: k, end: false}] {
				all = append(all, u)
			}
		}
	}
	return all
}

// arrivals finds the earliest time of every erased revision. It follows a usable
// revision of each input and the end of the revision before it by at least one
// nanosecond, as the scope clock does.
type arrivals struct {
	*precedence

	queue schedule
	known map[string][]time.Time
	// Records whose next revision is in the queue.
	waiting map[string]bool
	// What must still happen before a revision ends, and when it ended.
	open []int
	ends []time.Time
}

// arrive holds unless some revision comes too late or, as in a cycle, never.
func (l *timeline) arrive() bool {
	g := l.precedence()
	a := &arrivals{
		precedence: g, queue: nil, known: map[string][]time.Time{}, waiting: map[string]bool{},
		open: make([]int, len(g.records)), ends: make([]time.Time, len(g.records)),
	}
	for k := range a.open {
		a.open[k] = len(g.users[k]) + 1
	}
	for id := range l.retired {
		if !a.add(id) {
			return false
		}
	}
	reached := 0
	for a.queue.Len() > 0 {
		next, _ := heap.Pop(&a.queue).(arrival)
		k := g.first[next.id] + len(a.known[next.id])
		a.waiting[next.id] = false
		a.known[next.id] = append(a.known[next.id], next.at)
		reached++
		for _, id := range append(a.finish(k, next.at), l.dependents[fieldLineage+"/"+next.id]...) {
			if l.retired[id] != "" && !a.add(id) {
				return false
			}
		}
	}
	return reached == len(g.records)
}

// finish ends a revision after its start and the ends of all its users. It
// returns the records whose last revision ended.
func (a *arrivals) finish(k int, at time.Time) []string {
	var ended []string
	queue := []int{k}
	for len(queue) > 0 {
		k = queue[0]
		queue = queue[1:]
		if a.open[k]--; a.open[k] > 0 {
			continue
		}
		// The arrivals are in order, so this is the latest one so far.
		a.ends[k] = at
		ended = append(ended, a.records[k])
		queue = append(queue, a.inputs[k]...)
	}
	return ended
}

// add queues the next revision of a record if everything before it is known. It
// fails if the revision comes too late.
func (a *arrivals) add(id string) bool {
	n := len(a.known[id])
	if a.waiting[id] || n == len(a.l.spans[id]) || (n > 0 && a.open[a.first[id]+n-1] > 0) {
		return true
	}
	at, ready := a.earliest(id, n)
	if !ready {
		return true
	}
	if s := a.l.spans[id][n]; s.to.Before(s.from) || s.stored.Before(s.from) || at.After(s.last()) {
		return false
	}
	a.waiting[id] = true
	heap.Push(&a.queue, arrival{at: at, id: id})
	return true
}

// earliest returns the first moment for a revision, once the times of enough
// inputs are known. They become known in order, so the first revision of an input
// that was still active is the earliest one.
func (a *arrivals) earliest(id string, n int) (time.Time, bool) {
	s, k := a.l.spans[id][n], id+"/"+erasedRevision(n)
	at := s.first()
	if n > 0 {
		at = later(at, a.ends[a.first[id]+n-1].Add(time.Nanosecond))
	}
	for {
		old := at
		for _, input := range a.l.inputs[k] {
			if input.relation != fieldLineage {
				continue
			}
			first, found := a.input(erased{id: id, n: n}, input.match, at)
			if !found {
				return at, false
			}
			at = later(at, first.Add(time.Nanosecond))
		}
		if at.Equal(old) {
			return at, true
		}
	}
}

// input returns the first known time of an input that is active after a moment.
func (a *arrivals) input(k erased, input string, at time.Time) (time.Time, bool) {
	gone := a.l.retired[input] != ""
	for n, s := range a.l.spans[input] {
		if gone && n >= len(a.known[input]) {
			break
		}
		if !s.to.After(at) || !a.l.fits(k, input, n) {
			continue
		}
		if gone {
			return a.known[input][n], true
		}
		return s.stored, true
	}
	return at, false
}

type arrival struct {
	at time.Time
	id string
}

// schedule is a heap of revisions by their earliest time.
type schedule []arrival

func (q *schedule) Len() int           { return len(*q) }
func (q *schedule) Less(a, b int) bool { return (*q)[a].at.Before((*q)[b].at) }
func (q *schedule) Swap(a, b int)      { (*q)[a], (*q)[b] = (*q)[b], (*q)[a] }

func (q *schedule) Push(x any) {
	next, _ := x.(arrival)
	*q = append(*q, next)
}

func (q *schedule) Pop() any {
	last := (*q)[len(*q)-1]
	*q = (*q)[:len(*q)-1]
	return last
}
