package main

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// span is the time during which an erased revision could have been active. It
// was stored between from and stored, and stayed active no longer than to. Work
// that needed it was stored after held, so it was still active then.
type span struct {
	from, stored, to, held time.Time
	// The time of storage is known and equals stored.
	exact bool
}

func (s span) active() bool { return s.to.After(s.from) }

// settle computes the spans of all erased revisions. An input precedes everything
// stored from it and its end ends their activity, so the bounds only narrow until
// nothing changes. The result does not depend on the order of the records.
func (i *inventory) settle(l *timeline) bool {
	for id := range l.retired {
		head := i.get("head/" + id)
		l.spans[id] = l.sighted(id, number(head, "revision")-1, moment(head, fieldRecordedAt))
	}
	for id := range l.dependents {
		if input, found := strings.CutPrefix(id, fieldLineage+"/"); found && l.retired[input] == "" {
			l.spans[input] = i.liveSpans(l, input)
		}
	}
	return l.bounded(slices.Collect(maps.Keys(l.retired))) && i.foreign(l) && i.agree(l)
}

// bounded narrows the spans until nothing changes, and reports whether they allow
// some time for every revision.
func (l *timeline) bounded(changed []string) bool {
	for len(changed) > 0 {
		l.narrowAll(changed)
		changed = l.bar()
	}
	return l.arrive()
}

// narrowAll narrows some records and everything that depends on their bounds.
func (l *timeline) narrowAll(queue []string) {
	queued := map[string]bool{}
	for _, id := range queue {
		queued[id] = true
	}
	push := func(ids ...string) {
		for _, id := range ids {
			if !queued[id] && l.retired[id] != "" {
				queued[id] = true
				queue = append(queue, id)
			}
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		queued[id] = false
		changed, inputs := l.narrow(id)
		push(inputs...)
		if changed {
			// Fewer revisions of its inputs may fit the new bounds.
			push(id)
			push(l.dependents[fieldLineage+"/"+id]...)
		}
	}
}

// erased is a revision of an erased record, counted from zero.
type erased struct {
	id string
	n  int
}

func (e erased) key() string { return e.id + "/" + erasedRevision(e.n) }

// bar excludes possible inputs that surely depend on the same record, or were
// surely not active when a revision was stored. It returns the records that lost
// one.
func (l *timeline) bar() []string {
	var changed []string
	unclear, g := l.unclear(), l.precedence()
	for id := range l.retired {
		lost := false
		for n := range l.spans[id] {
			for _, u := range g.late(id, n) {
				lost = l.exclude(id, n, u) || lost
			}
		}
		if l.barCircles(id, unclear) || lost {
			changed = append(changed, id)
		}
	}
	return changed
}

// barCircles excludes the possible inputs of a record that surely depend on it.
func (l *timeline) barCircles(id string, unclear map[erased]bool) bool {
	open := l.doubtful(id, unclear)
	if len(open) == 0 {
		return false
	}
	lost, bound := false, l.bound(id)
	for _, u := range open {
		if !bound[u.key()] {
			continue
		}
		for n := range l.spans[id] {
			lost = l.exclude(id, n, u) || lost
		}
	}
	return lost
}

// exclude reports whether the input was possible before.
func (l *timeline) exclude(id string, n int, input erased) bool {
	k := erased{id: id, n: n}
	if l.barred[k][input] {
		return false
	}
	if l.barred[k] == nil {
		l.barred[k] = map[erased]bool{}
	}
	l.barred[k][input] = true
	return true
}

// unclear lists the revisions with more than one possible origin: some input of
// theirs, direct or not, could be one of several revisions. The others need no
// search, because foreign follows them exactly.
func (l *timeline) unclear() map[erased]bool {
	users := map[erased][]erased{}
	var queue []erased
	for id := range l.retired {
		for n := range l.spans[id] {
			k := erased{id: id, n: n}
			for _, open := range l.alternatives(id, n) {
				if len(open) > 1 {
					queue = append(queue, k)
				}
				for _, input := range open {
					users[input] = append(users[input], k)
				}
			}
		}
	}
	all := map[erased]bool{}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if !all[k] {
			all[k] = true
			queue = append(queue, users[k]...)
		}
	}
	return all
}

// doubtful lists the possible inputs of a record that need a search.
func (l *timeline) doubtful(id string, unclear map[erased]bool) []erased {
	var all []erased
	for n := range l.spans[id] {
		for _, open := range l.alternatives(id, n) {
			if len(open) > 1 || slices.ContainsFunc(open, func(k erased) bool { return unclear[k] }) {
				all = append(all, open...)
			}
		}
	}
	return all
}

// alternatives lists the revisions that fit each erased input of a revision.
func (l *timeline) alternatives(id string, n int) [][]erased {
	var all [][]erased
	for _, input := range l.inputs[id+"/"+erasedRevision(n)] {
		if input.relation != fieldLineage || l.retired[input.match] == "" {
			continue
		}
		var open []erased
		for m := range l.spans[input.match] {
			if l.fits(erased{id: id, n: n}, input.match, m) {
				open = append(open, erased{id: input.match, n: m})
			}
		}
		all = append(all, open)
	}
	return all
}

func (i *inventory) liveSpans(l *timeline, id string) []span {
	n := number(i.get("head/"+id), "revision")
	all := make([]span, 0, n)
	for j := uint64(1); j <= n; j++ {
		k := "record/" + id + "/" + paddedRevision(j)
		at := moment(i.get(k), fieldRecordedAt)
		all = append(all, span{from: at, stored: at, to: i.lifetime(l, k).at, held: time.Time{}, exact: true})
	}
	return all
}

// narrow applies the bounds of all inputs and of the revisions around it to a
// record. It returns the inputs whose own bounds changed.
func (l *timeline) narrow(id string) (bool, []string) {
	changed := false
	var inputs []string
	all := l.spans[id]
	for j := range all {
		s := &all[j]
		old := *s
		if j > 0 {
			// The earlier revision was replaced after its last use.
			s.from = later(s.from, later(all[j-1].from, all[j-1].held))
		}
		if j+1 < len(all) {
			s.to = sooner(s.to, all[j+1].stored)
		}
		for _, input := range l.inputs[id+"/"+paddedRevision(uint64(j)+1)] {
			if input.relation != fieldLineage {
				continue
			}
			first, end, only := l.reach(erased{id: id, n: j}, input.match)
			s.from = later(s.from, first)
			s.to = sooner(s.to, end)
			if only != nil && l.retired[input.match] != "" && *only != only.before(*s) {
				*only = only.before(*s)
				inputs = append(inputs, input.match)
			}
		}
		s.stored = sooner(s.stored, s.to)
		changed = changed || *s != old
	}
	return changed, inputs
}

// before narrows the only possible input of a revision: it was stored before
// that revision and was still active then.
func (s span) before(next span) span {
	s.held = later(s.held, later(next.from, next.held))
	s.stored = sooner(s.stored, next.stored)
	return s
}

func sooner(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// foreign holds because no revision may depend on its own record, not even
// through other inputs. Only a later revision could.
func (i *inventory) foreign(l *timeline) bool {
	for k := range i.input {
		parts := strings.Split(k, "/")
		if parts[0] != kindRecord || strings.HasSuffix(k, "/"+paddedRevision(1)) {
			continue
		}
		if i.returns(l, k, false) {
			return false
		}
	}
	return true
}

// circular reports whether a choice of inputs lets an erased record depend on
// itself. Content that survives never depends on erased content, so the search
// stops there.
func (i *inventory) circular(l *timeline) bool {
	for id := range l.retired {
		for n := 1; n < len(l.spans[id]); n++ {
			if i.returns(l, kindRecord+"/"+id+"/"+erasedRevision(n), true) {
				return true
			}
		}
	}
	return false
}

// returns reports whether the inputs of a revision lead back to its record.
func (i *inventory) returns(l *timeline, k string, erasedOnly bool) bool {
	id := strings.Split(k, "/")[1]
	seen := map[string]bool{}
	queue := []string{k}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		records, inputs := i.known(l, next)
		if slices.Contains(records, id) {
			return true
		}
		for _, input := range inputs {
			if !seen[input] && (!erasedOnly || i.deleted(input)) {
				seen[input] = true
				queue = append(queue, input)
			}
		}
	}
	return false
}

// known lists the input records of a revision and their exact revisions. For an
// erased one the revision is exact only when a single one fits.
func (i *inventory) known(l *timeline, k string) ([]string, []string) {
	var records, all []string
	if r := i.get(k); r != nil {
		for _, v := range items(r, fieldLineage) {
			ref, _ := v.(object)
			records = append(records, hash(text(ref, "record_id")))
			all = append(all, refKey(ref))
		}
		return records, all
	}
	parts := strings.Split(k, "/")
	n, _ := strconv.Atoi(parts[2])
	if n > len(l.spans[parts[1]]) {
		return nil, nil
	}
	for _, input := range l.inputs[parts[1]+"/"+parts[2]] {
		if input.relation != fieldLineage {
			continue
		}
		records = append(records, input.match)
		var fits, last uint64
		for m := range l.spans[input.match] {
			if l.fits(erased{id: parts[1], n: n - 1}, input.match, m) {
				fits++
				last = uint64(m) + 1
			}
		}
		if fits == 1 {
			all = append(all, "record/"+input.match+"/"+paddedRevision(last))
		}
	}
	return records, all
}

// usable reports whether a revision stored within the window could depend on s.
// Its own decision comes first and may not end the input.
func (s span) usable(window span) bool {
	return s.active() && s.from.Before(window.stored) && s.to.After(later(window.from, window.held))
}

// fits reports whether a revision of one record could be the input of an erased
// revision.
func (l *timeline) fits(k erased, input string, n int) bool {
	return l.spans[input][n].usable(l.spans[k.id][k.n]) && !l.barred[k][erased{id: input, n: n}]
}

// reach returns the first moment at which a usable revision could be stored, the
// last one at which it was active, and the revision itself if there is only one.
func (l *timeline) reach(k erased, input string) (time.Time, time.Time, *span) {
	var first, end time.Time
	var only *span
	fits := 0
	all := l.spans[input]
	for n := range all {
		s := &all[n]
		if !l.fits(k, input, n) {
			continue
		}
		if fits == 0 || s.from.Before(first) {
			first = s.from
		}
		end = later(end, s.to)
		only = s
		fits++
	}
	if fits != 1 {
		only = nil
	}
	return first, end, only
}

func (s span) first() time.Time {
	if s.exact {
		return s.stored
	}
	return s.from.Add(time.Nanosecond)
}

func (s span) last() time.Time {
	if s.exact {
		return s.stored
	}
	return s.stored.Add(-time.Nanosecond)
}

// sighted narrows the spans by everything that survivors remember.
func (l *timeline) sighted(id string, n uint64, end time.Time) []span {
	all := make([]span, n)
	for j := range all {
		all[j] = span{from: time.Time{}, stored: end, to: end, held: time.Time{}, exact: false}
	}
	for _, seen := range l.sightings[id] {
		for j := range all {
			all[j] = all[j].narrowed(uint64(j)+1, seen)
		}
	}
	return all
}

// narrowed applies a comparison with one revision, or its own decision, to any
// revision of the same record.
func (s span) narrowed(revision uint64, seen sighting) span {
	own := revision == seen.revision && seen.created
	s.exact = s.exact || own
	if revision <= seen.revision {
		s.stored = sooner(s.stored, seen.at)
	}
	if own || revision > seen.revision {
		s.from = later(s.from, seen.at)
	}
	if revision < seen.revision || revision == seen.revision && seen.ended {
		s.to = sooner(s.to, seen.at)
	}
	return s
}

// contents compares the edges of an erased record with the proposals that its
// withdrawal marked. Every erased revision came from one of them.
func (i *inventory) contents(l *timeline) bool {
	times := map[string]*withdrawal{}
	for _, w := range l.withdrawals {
		times[w.at] = w
	}
	known := map[*withdrawal]map[string][]origin{}
	for op, marks := range l.marked {
		if w := l.withdrawals[op]; w != nil {
			stages := i.markedStages(l, marks)
			if stages == nil {
				continue
			}
			known[w] = map[string][]origin{}
			for _, o := range stages {
				known[w][o.sources] = append(known[w][o.sources], o)
			}
		}
	}
	for id, at := range l.retired {
		stages := known[times[at]]
		if stages == nil {
			continue
		}
		for n := uint64(1); n < number(i.get("head/"+id), "revision"); n++ {
			inputs := l.inputs[id+"/"+paddedRevision(n)]
			sources, lineage := contentOf(inputs)
			if !slices.ContainsFunc(stages[sources], func(o origin) bool {
				return o.produces(lineage) && l.committable(o, l.spans[id][n-1])
			}) {
				return false
			}
		}
	}
	return true
}

// origin is a proposal revision that may have produced an erased one.
type origin struct {
	stage

	revision uint64
	review   *review
}

// committable holds because Commit takes only the current revision of a proposal
// in its own epoch.
func (l *timeline) committable(o origin, window span) bool {
	if o.epoch < l.epochSince(window.from) || o.epoch > l.epochAt(window.stored) {
		return false
	}
	return !slices.ContainsFunc(o.review.commits, func(c commit) bool {
		return c.revision > o.revision && !c.at.After(window.from) ||
			c.revision < o.revision && !c.at.Before(window.stored)
	})
}

// markedStages returns nothing unless every marked proposal is known in full.
func (i *inventory) markedStages(l *timeline, marks []string) []origin {
	var all []origin
	for _, id := range marks {
		r := l.reviews[id]
		if r == nil || uint64(len(r.stages)) != i.reviews[id] {
			return nil
		}
		for n, s := range r.stages {
			all = append(all, origin{stage: s, revision: n, review: r})
		}
	}
	return all
}

// contentOf splits the edges of an erased revision into its ordered sources and
// its input records.
func contentOf(inputs []edge) (string, map[string]bool) {
	var sources []string
	lineage := map[string]bool{}
	for _, input := range inputs {
		if input.relation == kindSource {
			sources = append(sources, input.match)
		} else {
			lineage[input.match] = true
		}
	}
	slices.Sort(sources)
	return strings.Join(slices.Compact(sources), " "), lineage
}

// produces allows more lineage than the proposal has: a duplicate also depends
// on its related revisions, and its mode was erased with it.
func (s stage) produces(lineage map[string]bool) bool {
	return !slices.ContainsFunc(s.lineage(), func(k string) bool { return !lineage[strings.Split(k, "/")[1]] })
}

// remnant is an erased revision that is known to have been stored before an
// epoch and to have stayed until another one.
type remnant struct {
	// The first revision of the same proposal. A Sweep that erases a proposal
	// stays on its first expired revision.
	first, key  string
	epoch, gone uint64
	proposal    bool
	// The withdrawal found the proposal alive, so no Sweep erased it before.
	kept bool
}

// remnants lists erased revisions that Sweeps must have read.
func (i *inventory) remnants(l *timeline) []remnant {
	var all []remnant
	for id, revisions := range i.reviews {
		if !i.deleted("proposal/" + id) {
			continue
		}
		var gone uint64
		kept := false
		if marks := l.markers[id]; len(marks) > 0 {
			gone, kept = l.withdrawals[marks[0]].epoch, l.kept[id]
		}
		for n := uint64(1); n <= revisions; n++ {
			if epoch, found := l.storedBy(id, n); found {
				first := "proposal_revision/" + id + "/" + paddedRevision(1)
				all = append(
					all,
					remnant{
						first:    first,
						key:      "proposal_revision/" + id + "/" + paddedRevision(n),
						epoch:    epoch,
						gone:     gone,
						proposal: true,
						kept:     kept,
					},
				)
			}
		}
	}
	return i.recordRemnants(l, all)
}

func (i *inventory) recordRemnants(l *timeline, all []remnant) []remnant {
	ends := map[string]uint64{}
	for _, w := range l.withdrawals {
		ends[w.at] = w.epoch
	}
	for id, seen := range l.sightings {
		for n := uint64(1); n < number(i.get("head/"+id), "revision"); n++ {
			known := slices.DeleteFunc(slices.Clone(seen), func(s sighting) bool { return s.revision < n })
			if len(known) == 0 {
				continue
			}
			first := slices.MinFunc(known, func(a, b sighting) int { return cmp.Compare(a.epoch, b.epoch) })
			all = append(all, remnant{
				first: "", key: "", epoch: first.epoch, gone: ends[l.retired[id]], proposal: false, kept: true,
			})
		}
	}
	return all
}

// storedBy returns the first epoch by which a proposal revision was stored.
func (l *timeline) storedBy(id string, n uint64) (uint64, bool) {
	epoch, found := uint64(0), false
	if r := l.reviews[id]; r != nil {
		for j, s := range r.stages {
			if j >= n && (!found || s.epoch < epoch) {
				epoch, found = s.epoch, true
			}
		}
	}
	if shared, extracted := l.extracts[id]; extracted && n == 1 {
		return shared, true
	}
	return epoch, found
}

// storedAfter returns the last epoch before which it cannot have been stored.
func (l *timeline) storedAfter(id string, n uint64) uint64 {
	epoch := l.extracts[id]
	if r := l.reviews[id]; r != nil {
		for j, s := range r.stages {
			if j <= n {
				epoch = max(epoch, s.epoch)
			}
		}
	}
	return epoch
}

type passage struct{ epoch, owned uint64 }

type found struct {
	steps uint64
	last  string
}

// readBy counts the remnants that a Sweep found, with the last proposal key and
// the erased row that the scan stopped at.
func (l *timeline) readBy(epoch, owned uint64, after string) (uint64, string) {
	k := passage{epoch: epoch, owned: owned}
	all, cached := l.passages[k]
	if !cached {
		for _, r := range l.remnants {
			if !l.met(r, epoch, owned) {
				continue
			}
			all.steps++
			switch {
			case !r.proposal:
			case r.kept:
				all.last = max(all.last, r.key)
			default:
				all.last = max(all.last, r.first)
			}
		}
		l.passages[k] = all
	}
	if after != "" && !l.live[after] &&
		!slices.ContainsFunc(l.stops[after], func(r remnant) bool { return l.met(r, epoch, owned) }) {
		return all.steps + 1, all.last
	}
	return all.steps, all.last
}

// met reports whether a Sweep must have read the remnant. An expired proposal is
// certain only for the first Sweep after its creation.
func (l *timeline) met(r remnant, epoch, owned uint64) bool {
	if r.epoch >= epoch || (r.gone != 0 && r.gone <= epoch+owned) {
		return false
	}
	first, _ := slices.BinarySearch(l.swept, r.epoch+1)
	return r.kept || l.swept[first] == epoch
}
