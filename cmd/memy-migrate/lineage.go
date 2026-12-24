package main

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// maximumLineage is the number of direct and indirect inputs that the
	// previous engine reads for one proposal or record.
	maximumLineage = 10_000
	// lineageChoices limits the unknown input revisions tried for one of them.
	lineageChoices = 100
)

// ancestry lists the direct inputs of every record revision. The links of an
// erased revision do not tell the revision of an input, so one input can have
// several alternatives.
type ancestry struct {
	inputs map[string][][]string
	bounds map[string]int
	// When each revision was active, if known.
	active map[string]birth
}

// readable holds because the previous engine refused content with more inputs.
func (i *inventory) readable(l *timeline) bool {
	a := ancestry{inputs: map[string][][]string{}, bounds: map[string]int{}, active: map[string]birth{}}
	for k := range i.input {
		if strings.HasPrefix(k, "record/") {
			a.inputs[k] = i.inputsOf(l, k)
		}
	}
	if len(a.inputs) <= maximumLineage {
		return true
	}
	for k := range a.inputs {
		a.active[k] = i.activity(l, k)
	}
	for k, inputs := range a.inputs {
		if !a.readable(inputs, i.commitTime(l, k)) {
			return false
		}
	}
	for k := range i.docs {
		if strings.HasPrefix(k, "proposal_revision/") && !a.readable(lineageOf(i.get(k)), always()) {
			return false
		}
	}
	return true
}

func always() birth {
	return birth{from: time.Time{}, to: time.Date(maximumYear, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// activity is the longest time in which a revision could have been active.
func (i *inventory) activity(l *timeline, k string) birth {
	if r := i.get(k); r != nil {
		return birth{from: moment(r, fieldRecordedAt), to: i.lifetime(l, k).at}
	}
	s := l.erasedSpan(k)
	return birth{from: s.from, to: s.to}
}

// commitTime is the time in which a revision could have been stored. All its
// inputs were active then.
func (i *inventory) commitTime(l *timeline, k string) birth {
	if r := i.get(k); r != nil {
		at := moment(r, fieldRecordedAt)
		return birth{from: at, to: at}
	}
	s := l.erasedSpan(k)
	return birth{from: s.from, to: s.stored}
}

func (l *timeline) erasedSpan(k string) span {
	parts := strings.Split(k, "/")
	n, _ := strconv.Atoi(parts[2])
	return l.spans[parts[1]][n-1]
}

func lineageOf(d object) [][]string {
	var all [][]string
	for _, v := range items(d, fieldLineage) {
		ref, _ := v.(object)
		all = append(all, []string{refKey(ref)})
	}
	return all
}

func (i *inventory) inputsOf(l *timeline, k string) [][]string {
	if !i.deleted(k) {
		return lineageOf(i.get(k))
	}
	var all [][]string
	parts := strings.Split(k, "/")
	n, _ := strconv.Atoi(parts[2])
	for _, input := range l.inputs[parts[1]+"/"+parts[2]] {
		if input.relation == fieldLineage {
			all = append(all, l.candidates(erased{id: parts[1], n: n - 1}, input.match))
		}
	}
	return all
}

// candidates lists the revisions of an input that an erased revision could use.
func (l *timeline) candidates(k erased, input string) []string {
	var all []string
	for n := range l.spans[input] {
		if l.fits(k, input, n) {
			all = append(all, "record/"+input+"/"+erasedRevision(n))
		}
	}
	return all
}

// bound counts shared inputs once for every path, up to the limit. Unknown
// revisions can refer to each other in a circle, which counts as the limit. So
// the result does not depend on where the count starts.
func (a *ancestry) bound(k string) int {
	if n, known := a.bounds[k]; known {
		return n
	}
	a.bounds[k] = maximumLineage + 1
	a.bounds[k] = a.sum(a.inputs[k])
	return a.bounds[k]
}

func (a *ancestry) sum(inputs [][]string) int {
	n := 0
	for _, input := range inputs {
		for _, k := range input {
			n = min(n+1+a.bound(k), maximumLineage+1)
		}
	}
	return n
}

// readable reports whether some choice of revisions stays within the limit.
func (a *ancestry) readable(inputs [][]string, at birth) bool {
	if a.sum(inputs) <= maximumLineage {
		return true
	}
	w := walk{a: a, at: at, choices: 0}
	return w.fits(inputs, map[string]string{}, always())
}

type walk struct {
	a *ancestry
	// When the result could have been stored.
	at      birth
	choices int
}

// fits follows inputs with one known revision first and then tries each
// revision of the others. All inputs were current at one time, so a record has
// the same revision everywhere.
func (w *walk) fits(pending [][]string, chosen map[string]string, common birth) bool {
	open, common, valid := w.follow(pending, chosen, common)
	if !valid || len(chosen)+len(open) > maximumLineage {
		return false
	}
	if len(open) == 0 {
		return true
	}
	ids := slices.Sorted(maps.Keys(open))
	rest := make([][]string, 0, len(ids))
	for _, id := range ids[1:] {
		rest = append(rest, open[id])
	}
	for _, k := range open[ids[0]] {
		if w.choices++; w.choices > lineageChoices {
			return true
		}
		if w.fits(append(slices.Clone(rest), []string{k}), maps.Clone(chosen), common) {
			return true
		}
	}
	return false
}

// follow adds all inputs with one known revision and returns the others. It
// fails if two inputs need different revisions of one record, or revisions that
// were never active together.
func (w *walk) follow(
	pending [][]string, chosen map[string]string, common birth,
) (map[string][]string, birth, bool) {
	// The caller keeps its list.
	pending = slices.Clone(pending)
	open := map[string][]string{}
	for len(pending) > 0 {
		input := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if len(input) == 0 {
			continue
		}
		id := strings.Split(input[0], "/")[1]
		if known, found := chosen[id]; found {
			if !slices.Contains(input, known) {
				return nil, common, false
			}
			continue
		}
		if len(input) > 1 {
			if input = shared(input, open[id]); len(input) == 0 {
				return nil, common, false
			}
			open[id] = input
			continue
		}
		chosen[id] = input[0]
		if active, known := w.a.active[input[0]]; known {
			common = common.with(active)
		}
		if len(chosen) > maximumLineage || !w.together(common) {
			return nil, common, false
		}
		pending = append(pending, w.a.inputs[input[0]]...)
	}
	return open, common, resolved(open, chosen)
}

// shared returns the revisions that fit both links to a record.
func shared(input, old []string) []string {
	if old == nil {
		return input
	}
	return slices.DeleteFunc(slices.Clone(input), func(k string) bool { return !slices.Contains(old, k) })
}

// together reports whether the chosen inputs were active at one time at which the
// result could have been stored. A replaced revision ends when the next begins.
func (w *walk) together(common birth) bool {
	return common.possible() && common.from.Before(w.at.to) && common.to.After(w.at.from)
}

// resolved removes the inputs that another one has decided.
func resolved(open map[string][]string, chosen map[string]string) bool {
	for id, known := range chosen {
		if input, found := open[id]; found && !slices.Contains(input, known) {
			return false
		}
		delete(open, id)
	}
	return true
}
