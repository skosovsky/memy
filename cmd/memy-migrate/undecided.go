package main

import (
	"math"
	"slices"
	"time"
)

// decider is an erased revision that may have changed other erased ones.
type decider struct {
	span

	// Hashed record ID and revision.
	id string
	n  uint64
}

// comparedDeciders limits the exact comparison, which reads all of them for each
// changed revision. In larger scopes only their number counts.
const comparedDeciders = 1024

type deciders struct {
	all []decider
	// Start and end of every window in order.
	from, stored []time.Time
	// Those that are known to have superseded something.
	closing map[string]bool
}

// undecided limits the changes that no survivor explains. Only revisions of
// other erased records could have decided them, each one at most once, while the
// changed revision was current, and never those that depend on it.
func (i *inventory) undecided(l *timeline) bool {
	d := l.deciders()
	for id := range l.retired {
		n := number(i.get("head/"+id), "revision") - 1
		// The head counts one write per revision, one per outside decision and
		// one for the withdrawal.
		version := i.input["head/"+id].version
		var visible, explained uint64
		for j := uint64(1); j <= n; j++ {
			k := "record/" + id + "/" + paddedRevision(j)
			if i.input[k].version < l.touched[k]+2 {
				return false
			}
			visible += l.touched[k]
			hidden := i.input[k].version - l.touched[k] - 2
			if hidden == 0 {
				continue
			}
			others := l.changes(d, id, j, hidden)
			own := uint64(0)
			if j < n {
				own = 1
			}
			if hidden > others+own {
				return false
			}
			explained += min(hidden, others)
		}
		if version < n+1+visible || version-n-1-visible > explained {
			return false
		}
	}
	return true
}

func (l *timeline) deciders() *deciders {
	d := &deciders{all: nil, from: nil, stored: nil, closing: map[string]bool{}}
	for id := range l.retired {
		for _, s := range l.sightings[id] {
			if s.created && s.state == stateSuperseded {
				d.closing[id+"/"+paddedRevision(s.revision)] = true
			}
		}
		n := uint64(0)
		for _, s := range l.spans[id] {
			n++
			d.all = append(d.all, decider{id: id, n: n, span: s})
			d.from, d.stored = append(d.from, s.from), append(d.stored, s.stored)
		}
	}
	for _, times := range [][]time.Time{d.from, d.stored} {
		slices.SortFunc(times, time.Time.Compare)
	}
	return d
}

// within counts windows that overlap the time between two moments.
func within(from, stored []time.Time, start, end time.Time) uint64 {
	n, _ := slices.BinarySearchFunc(from, end, time.Time.Compare)
	early, _ := slices.BinarySearchFunc(stored, start, time.Time.Compare)
	return uint64(max(n-early, 0))
}

// changeable returns the time during which others could change a revision, and
// whether a survivor superseded it at the end.
func (l *timeline) changeable(id string, j uint64) (time.Time, time.Time, bool) {
	own := l.spans[id][j-1]
	start, end := own.from, l.moment(id)
	if j < uint64(len(l.spans[id])) {
		end = l.spans[id][j].stored
	}
	closed := false
	for _, s := range l.sightings[id] {
		if s.revision == j && s.closed {
			closed = true
			if s.at.Before(end) {
				end = s.at
			}
		}
	}
	return start, end, closed
}

// changes counts the other records that may have changed a revision, up to the
// needed number.
func (l *timeline) changes(d *deciders, id string, j, needed uint64) uint64 {
	start, end, closed := l.changeable(id, j)
	if n := within(d.from, d.stored, start, end); n < needed || len(d.all) > comparedDeciders {
		return min(n, needed)
	}
	_, inputs := contentOf(l.inputs[id+"/"+paddedRevision(j)])
	bound := l.bound(id)
	var count, closing uint64
	for _, c := range d.all {
		k := c.id + "/" + paddedRevision(c.n)
		if c.id == id || !c.from.Before(end) || c.stored.Before(start) || bound[k] || (c.n == 1 && inputs[c.id]) {
			continue
		}
		if d.closing[k] {
			closing = 1
			continue
		}
		if count++; count == needed {
			return needed
		}
	}
	if closed {
		return count
	}
	return min(needed, count+closing)
}

func (l *timeline) moment(id string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, l.retired[id])
	return at.UTC()
}

// bound lists erased revisions that surely depend on a record. While they were
// stored, its current revision was their input.
func (l *timeline) bound(id string) map[string]bool {
	all := map[string]bool{}
	queue := []string{id}
	for len(queue) > 0 {
		input := queue[0]
		queue = queue[1:]
		for _, next := range l.dependents[fieldLineage+"/"+input] {
			added := false
			for n := range l.spans[next] {
				k := next + "/" + erasedRevision(n)
				depends := slices.ContainsFunc(l.inputs[k], func(e edge) bool {
					return e.relation == fieldLineage && e.match == input
				})
				if l.retired[next] == "" || all[k] || !depends ||
					(input != id && !l.only(all, erased{id: next, n: n}, input)) {
					continue
				}
				all[k], added = true, true
			}
			if added {
				queue = append(queue, next)
			}
		}
	}
	return all
}

// only reports whether every revision of an input that fits is already bound.
func (l *timeline) only(all map[string]bool, k erased, input string) bool {
	for n := range l.spans[input] {
		if l.fits(k, input, n) && !all[input+"/"+erasedRevision(n)] {
			return false
		}
	}
	return true
}

// room holds because every writer of the scope clock moves it by at least one
// nanosecond, and a Sweep between two events is one of them.
func (l *timeline) room(from, to event, last bool) bool {
	n, _ := slices.BinarySearch(l.swept, from.epoch+1)
	limit := to.epoch
	if limit < math.MaxUint64 {
		limit++
	}
	m, _ := slices.BinarySearch(l.swept, limit)
	hidden := m - n
	if last {
		// The last Sweep left its own time on the clock.
		hidden--
	}
	first, _ := slices.BinarySearchFunc(l.decided, from.at, time.Time.Compare)
	next, _ := slices.BinarySearchFunc(l.decided, to.at, time.Time.Compare)
	return hidden <= 0 || to.at.Sub(from.at) > time.Duration(hidden+next-first)
}
