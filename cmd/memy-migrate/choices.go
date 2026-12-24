package main

import (
	"maps"
	"slices"
)

const (
	// Attempts to give unclear inputs one revision, for one scope.
	triedChoices = 1000
	// Steps of all attempts for one scope.
	triedSteps = 10000000
	// The first search gets this part of the attempts.
	searchedFirst = 4
)

// choices looks for one revision of every unclear input such that all of them are
// possible together. It stops at a limit, which depends only on the scope.
type choices struct {
	i    *inventory
	left int
}

// question is an input that several revisions fit.
type question struct {
	k     erased
	input string
	open  []int
}

// agree reports whether every input can have one revision. Most scopes have an
// answer that is found at once. Otherwise it drops each revision that is
// impossible alone, so that a contradiction does not hide behind unrelated
// questions, and searches again. Beyond the limit the answer is yes.
func (i *inventory) agree(l *timeline) bool {
	limit := min(triedChoices, triedSteps/l.effort())
	c := &choices{i: i, left: limit / searchedFirst}
	if found := c.solve(l); found || c.left > 0 {
		return found
	}
	c.left = limit - limit/searchedFirst
	for changed := true; changed; {
		changed = false
		for _, q := range l.questions() {
			dropped, possible := c.drop(l, q)
			if !possible {
				return false
			}
			changed = changed || dropped
		}
	}
	return c.solve(l) || c.left == 0
}

// effort estimates one attempt. It compares every input with all its revisions
// and follows the order of all revisions from each one with an unclear input.
func (l *timeline) effort() int {
	pairs, revisions := 1, 0
	for id := range l.retired {
		for n := range l.spans[id] {
			revisions++
			for _, input := range l.inputs[id+"/"+erasedRevision(n)] {
				// A source may have the name of a record.
				if input.relation == fieldLineage {
					pairs += len(l.spans[input.match])
				}
			}
		}
	}
	unclear := map[erased]bool{}
	for _, q := range l.questions() {
		unclear[q.k] = true
	}
	return pairs + revisions*len(unclear)
}

// drop excludes the answers that are impossible alone. One must remain.
func (c *choices) drop(l *timeline, q question) (bool, bool) {
	var wrong []int
	for _, n := range q.open {
		if c.left == 0 {
			break
		}
		if c.try(l, q, n) == nil {
			wrong = append(wrong, n)
		}
	}
	for _, n := range wrong {
		l.exclude(q.k.id, q.k.n, erased{id: q.input, n: n})
	}
	if len(wrong) == 0 {
		return false, true
	}
	// The other bounds follow from the answers that remain.
	return true, len(wrong) < len(q.open) && c.valid(l, q)
}

// try returns the timeline in which an input is one revision, if it is possible.
func (c *choices) try(l *timeline, q question, chosen int) *timeline {
	c.left--
	next := l.branch()
	for _, n := range q.open {
		if n != chosen {
			next.exclude(q.k.id, q.k.n, erased{id: q.input, n: n})
		}
	}
	if !c.valid(next, q) {
		return nil
	}
	return next
}

// valid narrows the bounds after an answer changed and reports whether they still
// allow a history.
func (c *choices) valid(l *timeline, q question) bool {
	return l.bounded([]string{q.k.id}) && !c.i.circular(l)
}

// solve finds an answer to every question, unless it reaches the limit.
func (c *choices) solve(l *timeline) bool {
	all := l.questions()
	if len(all) == 0 {
		return true
	}
	for _, n := range all[0].open {
		if c.left == 0 {
			break
		}
		if next := c.try(l, all[0], n); next != nil && c.solve(next) {
			return true
		}
	}
	return false
}

// branch copies what a choice can change.
func (l *timeline) branch() *timeline {
	next := *l
	next.spans = make(map[string][]span, len(l.spans))
	for id, all := range l.spans {
		next.spans[id] = slices.Clone(all)
	}
	next.barred = make(map[erased]map[erased]bool, len(l.barred))
	for k, all := range l.barred {
		next.barred[k] = maps.Clone(all)
	}
	return &next
}

// questions lists the unclear inputs in a fixed order.
func (l *timeline) questions() []question {
	var all []question
	for _, id := range slices.Sorted(maps.Keys(l.retired)) {
		for n := range l.spans[id] {
			k := erased{id: id, n: n}
			for _, input := range l.inputs[k.key()] {
				if input.relation != fieldLineage {
					continue
				}
				if open := l.open(k, input.match); len(open) > 1 {
					all = append(all, question{k: k, input: input.match, open: open})
				}
			}
		}
	}
	return all
}

// open lists the revisions of an input that fit an erased revision.
func (l *timeline) open(k erased, input string) []int {
	var all []int
	for n := range l.spans[input] {
		if l.fits(k, input, n) {
			all = append(all, n)
		}
	}
	return all
}
