package main

import (
	"math"
	"slices"
)

// period is a gap between two Forgets of one selector. At most one
// reintroduction fits, since the next one needs a new withdrawal.
type period struct {
	from, to uint64
	group    *group
	owner    int
	visited  bool
}

type group struct {
	periods  []*period
	capacity uint64
	used     uint64
	visited  bool
}

type matching struct {
	epochs []uint64
	groups []*group
}

// released assigns every reintroduction to one withdrawal that it lifted. The
// CAS of each ledger row fixes how many it had, its value whether the last
// withdrawal is lifted. Live content limits the epoch of that last lift.
func (i *inventory) released(l *timeline) bool {
	m := &matching{epochs: l.readmits, groups: nil}
	for ledger, cuts := range l.withdrawn {
		slices.Sort(cuts)
		limit, found := l.limits[ledger]
		if !found {
			limit = math.MaxUint64
		}
		if !m.ledger(i.input[ledger], cuts, limit, func(cut uint64) (uint64, bool) {
			born, found := l.required[lift{ledger: ledger, cut: cut}]
			return born, found
		}) || (l.permanent[ledger] && i.input[ledger].version > uint64(len(cuts))) {
			return false
		}
	}
	for n := range m.epochs {
		if !m.first(n) && !m.place(n) {
			return false
		}
		m.reset()
	}
	return true
}

func (m *matching) ledger(r *row, cuts []uint64, limit uint64, required func(uint64) (uint64, bool)) bool {
	if r == nil || r.version < uint64(len(cuts)) {
		return false
	}
	lifts := r.version - uint64(len(cuts))
	inner := &group{periods: nil, capacity: 0, used: 0, visited: false}
	for n, cut := range cuts {
		born, needed := required(cut)
		end := limit
		switch {
		case n+1 < len(cuts):
			end = cuts[n+1] - 1
		case r.data == nil:
			needed = true
		case needed:
			return false
		}
		if !needed {
			if n+1 < len(cuts) {
				inner.add(cut, end)
			}
			continue
		}
		if lifts == 0 {
			return false
		}
		if born > 0 {
			end = min(end, born)
		}
		lifts--
		single := &group{periods: nil, capacity: 1, used: 0, visited: false}
		single.add(cut, end)
		m.groups = append(m.groups, single)
	}
	if inner.capacity = lifts; lifts > 0 {
		m.groups = append(m.groups, inner)
	}
	return lifts <= uint64(len(inner.periods))
}

func (g *group) add(from, to uint64) {
	g.periods = append(g.periods, &period{from: from, to: to, group: g, owner: -1, visited: false})
}

func (g *group) at(epoch uint64) *period {
	n, _ := slices.BinarySearchFunc(g.periods, epoch, func(p *period, e uint64) int {
		if p.to < e {
			return -1
		}
		return 1
	})
	if n == len(g.periods) || g.periods[n].from >= epoch {
		return nil
	}
	return g.periods[n]
}

// first takes the free period that ends soonest, which is enough unless an
// inner group has to choose between its periods.
func (m *matching) first(n int) bool {
	var best *period
	for _, g := range m.groups {
		p := g.at(m.epochs[n])
		if p != nil && p.owner < 0 && g.used < g.capacity && (best == nil || p.to < best.to) {
			best = p
		}
	}
	if best == nil {
		return false
	}
	best.owner = n
	best.group.used++
	return true
}

func (m *matching) reset() {
	for _, g := range m.groups {
		if g.visited || slices.ContainsFunc(g.periods, func(p *period) bool { return p.visited }) {
			g.visited = false
			for _, p := range g.periods {
				p.visited = false
			}
		}
	}
}

// place moves earlier choices along an augmenting path.
func (m *matching) place(n int) bool {
	for _, g := range m.groups {
		p := g.at(m.epochs[n])
		if p == nil || p.visited {
			continue
		}
		p.visited = true
		if p.owner >= 0 {
			if m.place(p.owner) {
				p.owner = n
				return true
			}
			continue
		}
		if g.used < g.capacity {
			p.owner = n
			g.used++
			return true
		}
		if m.vacate(g) {
			p.owner = n
			return true
		}
	}
	return false
}

func (m *matching) vacate(g *group) bool {
	if g.visited {
		return false
	}
	g.visited = true
	for _, p := range g.periods {
		if p.owner < 0 || p.visited {
			continue
		}
		p.visited = true
		if m.place(p.owner) {
			p.owner = -1
			return true
		}
	}
	return false
}
