package main

import (
	"cmp"
	"math/big"
	"slices"
	"strings"
)

// weight is the most steps that content could take from an epoch on.
type weight struct{ epoch, steps uint64 }

// presence sums the steps of erased content by the first epoch in which it
// could be stored and the last one in which it could still be found.
type presence struct{ stored, gone []weight }

func (p *presence) add(stored, gone, steps uint64) {
	p.stored = append(p.stored, weight{epoch: stored, steps: steps})
	p.gone = append(p.gone, weight{epoch: gone, steps: steps})
}

func (p *presence) at(epoch uint64) uint64 { return total(p.stored, epoch) - total(p.gone, epoch) }

func (p *presence) prepare() { p.stored, p.gone = summed(p.stored), summed(p.gone) }

// relic is an erased proposal as Sweeps could have met it.
type relic struct {
	id        string
	revisions uint64
	// The epoch of the last revision, and of the first withdrawal that marked it.
	complete, gone uint64
	// The withdrawal found it alive, so no Sweep erased it.
	kept bool
	// It was never marked, so a Sweep must have erased it.
	expired bool
	// The epoch after which each revision could be stored.
	after []uint64
}

// weigh prepares sums over everything that maintenance could have met.
func (i *inventory) weigh(l *timeline) bool {
	for k := range i.input {
		parts := strings.Split(k, "/")
		if parts[0] == kindEdge && parts[1] == kindRecord && i.deleted(k) {
			l.members[parts[2]]++
			l.links[parts[3]+"/"+parts[4]+"/"+l.retired[parts[2]]]++
		}
	}
	ends := map[string]*withdrawal{}
	for _, w := range l.withdrawals {
		w.first = w.epoch
		ends[w.at] = w
	}
	for id, at := range l.retired {
		w := ends[at]
		for _, s := range l.spans[id] {
			since := l.epochSince(s.from)
			w.first = min(w.first, since)
			l.lost.add(since, w.epoch, 1)
		}
	}
	origins := i.origins(l)
	for id, revisions := range i.reviews {
		if i.deleted("proposal/" + id) {
			l.addRelic(i.relic(l, origins, id, revisions))
		}
	}
	l.lost.prepare()
	l.read.prepare()
	l.erasure.prepare()
	return true
}

func (l *timeline) addRelic(r relic) {
	l.placed["proposal_revision/"+r.id+"/"] = len(l.relics)
	l.relics = append(l.relics, r)
	l.kept[r.id] = r.kept
	for _, epoch := range r.after {
		l.read.add(epoch, r.gone, 1)
	}
	if !r.kept {
		// The Sweep that erases a proposal reads each of its revisions again and
		// closes one more page.
		l.erasure.add(r.complete, r.gone, r.revisions+1)
	}
}

func (i *inventory) relic(l *timeline, origins map[string]bool, id string, revisions uint64) relic {
	r := relic{
		id: id, revisions: revisions, complete: 0, gone: 0, kept: false, expired: len(l.markers[id]) == 0, after: nil,
	}
	if len(l.swept) > 0 {
		// A Sweep finishes its withdrawals before it reads proposals.
		r.gone = l.swept[len(l.swept)-1]
		r.gone += l.ownedAfter(r.gone)
	}
	var made uint64
	if !r.expired {
		w := l.withdrawals[l.markers[id][0]]
		r.gone, r.kept = w.epoch, i.found(l, origins, w, id)
	}
	if revisions == 1 {
		made = l.madeIn(id)
	}
	for n := uint64(1); n <= revisions; n++ {
		r.after = append(r.after, max(l.storedAfter(id, n), made))
	}
	r.complete = r.after[revisions-1]
	return r
}

// madeIn returns the lowest epoch of a proposal with one revision that a record
// withdrawal marked: it produced one of the erased revisions in the same epoch.
func (l *timeline) madeIn(id string) uint64 {
	var made uint64
	for _, op := range l.markers[id] {
		if w := l.withdrawals[op]; w.kind == kindRecord {
			made = max(made, w.first)
		}
	}
	return made
}

// origins indexes erased revisions by withdrawal time, sources and each input.
func (i *inventory) origins(l *timeline) map[string]bool {
	all := map[string]bool{}
	for id, at := range l.retired {
		for n := range l.spans[id] {
			sources, lineage := contentOf(l.inputs[id+"/"+paddedRevision(uint64(n)+1)])
			all[at], all[at+"|"+sources] = true, true
			for input := range lineage {
				all[at+"|"+sources+"|"+input] = true
			}
		}
	}
	return all
}

// found reports whether the withdrawal marked the proposal for its own content.
// Otherwise one of the records erased with it could have come from the proposal.
func (i *inventory) found(l *timeline, origins map[string]bool, w *withdrawal, id string) bool {
	if w.kind == kindRecord {
		return false
	}
	stages := i.markedStages(l, []string{id})
	if stages == nil {
		return !origins[w.at]
	}
	return !slices.ContainsFunc(stages, func(o origin) bool {
		k := w.at + "|" + o.sources
		if !origins[k] {
			return false
		}
		return !slices.ContainsFunc(o.lineage(), func(input string) bool {
			return !origins[k+"|"+strings.Split(input, "/")[1]]
		})
	})
}

// summed sorts the weights and adds up the steps.
func summed(all []weight) []weight {
	slices.SortFunc(all, func(a, b weight) int { return cmp.Compare(a.epoch, b.epoch) })
	for j := 1; j < len(all); j++ {
		all[j].steps += all[j-1].steps
	}
	return all
}

// total adds the steps of every weight before the epoch.
func total(all []weight, epoch uint64) uint64 {
	n, _ := slices.BinarySearchFunc(all, epoch, func(w weight, e uint64) int {
		if w.epoch < e {
			return -1
		}
		return 1
	})
	if n == 0 {
		return 0
	}
	return all[n-1].steps
}

// purgeCalls counts the slowest cleanup: one call for every row that a phase
// reads, at least one for each phase, and two writes for each chunk. The scope
// stays closed, so only rows that were present at its epoch count.
func (i *inventory) purgeCalls(l *timeline, op string, queued, chunks uint64) uint64 {
	w := l.withdrawals[hash(op)]
	seed := uint64(1)
	switch w.kind {
	case kindRecord:
	case kindSource:
		seed = max(1, l.links[kindSource+"/"+w.target+"/"+w.at])
	default:
		seed = max(1, queued)
	}
	steps := seed
	for n := uint64(1); n <= queued; n++ {
		id := hash(text(i.get(key(purgeWork, op)+"/queue/"+paddedRevision(n)), "id"))
		var links, members, revisions uint64
		if l.retired[id] == w.at {
			links, members = l.links[fieldLineage+"/"+id+"/"+w.at], l.members[id]
			revisions = uint64(len(l.spans[id]))
		}
		steps += max(1, links) + max(1, revisions) + max(1, members) + 1
	}
	// The scan for proposals and the last look for a marked one.
	return 1 + steps + 1 + 2*chunks
}

// purgeBound adds the proposals that the cleanup may have found and erased.
func (i *inventory) purgeBound(l *timeline, op string, queued, chunks uint64) uint64 {
	w := l.withdrawals[hash(op)]
	steps := i.purgeCalls(l, op, queued, chunks) + max(1, before(l.proposed, w.epoch)+l.read.at(w.epoch))
	for _, id := range l.marked[hash(op)] {
		steps += 2
		if l.markers[id][0] == hash(op) {
			steps += max(1, i.reviews[id]) - 1
		}
	}
	return steps
}

// sweepBound counts the slowest Sweep of an epoch, without its withdrawals.
func (l *timeline) sweepBound(epoch uint64, records, proposals []sweepable) uint64 {
	return 2 + before(records, epoch) + before(proposals, epoch) + l.lost.at(epoch) + l.read.at(epoch)
}

// smallScope limits the exact search for possible Sweep versions. With more
// erased proposals nearly every version between the bounds is possible.
const smallScope = 64

// scan is one possible place of a finished Sweep: its epoch, the withdrawals
// that it started, and the last proposal revision that it read.
type scan struct {
	epoch, owned uint64
	after        string
	// Retried participants of an unfinished withdrawal wrote the job as well.
	open bool
}

// outcome is every number of steps that a Sweep could take for erased content.
type outcome struct {
	least uint64
	steps *big.Int
}

// possible reports whether some fate of every erased proposal gives a Sweep
// exactly this many steps for erased content.
func (l *timeline) possible(s scan, steps uint64) bool {
	if len(l.relics) > smallScope {
		return l.plausible(s, steps)
	}
	all, cached := l.outcomes[s]
	if !cached {
		all = l.outcome(s)
		l.outcomes[s] = all
	}
	if s.open {
		return all.steps.BitLen() > 0 && steps >= all.least
	}
	return new(big.Int).And(all.steps, single(steps)).BitLen() > 0
}

func single(n uint64) *big.Int { return new(big.Int).Lsh(big.NewInt(1), uint(n)) }

func (l *timeline) outcome(s scan) outcome {
	var certain uint64
	for _, r := range l.remnants {
		if !r.proposal && l.met(r, s.epoch, s.owned) {
			certain++
		}
	}
	// Every number of erased records between the certain and the possible ones.
	sums := new(big.Int).Sub(single(max(certain, l.lost.at(s.epoch))+1), single(certain))
	least := certain
	for _, r := range l.relics {
		fates := l.fates(r, s)
		if len(fates) == 0 {
			return outcome{least: 0, steps: new(big.Int)}
		}
		least += slices.Min(fates)
		next := new(big.Int)
		for _, n := range fates {
			next.Or(next, new(big.Int).Lsh(sums, uint(n)))
		}
		sums = next
	}
	return outcome{least: least, steps: sums}
}

// plausible compares only the bounds and the proposal at the scan position.
func (l *timeline) plausible(s scan, steps uint64) bool {
	most := l.lost.at(s.epoch) + l.read.at(s.epoch) + l.erasure.at(s.epoch)
	n, found := l.placed[strings.TrimSuffix(s.after, s.after[strings.LastIndex(s.after, "/")+1:])]
	if !found {
		return s.open || steps <= most
	}
	r := l.relics[n]
	fates := l.fates(r, s)
	if len(fates) == 0 || steps < slices.Min(fates) {
		return false
	}
	_, own := l.present(r, s.epoch)
	if !r.kept && r.complete < s.epoch {
		own += r.revisions + 1
	}
	return s.open || steps <= most-own+slices.Max(fates)
}

func (r relic) holds(k string) bool { return strings.HasPrefix(k, "proposal_revision/"+r.id+"/") }

// fates lists how many steps an erased proposal could take in a Sweep. The scan
// position is the last revision that it read outside of an erasure.
func (l *timeline) fates(r relic, s scan) []uint64 {
	stopped := r.holds(s.after)
	if !r.expired && r.gone <= s.epoch+s.owned {
		if stopped {
			return nil
		}
		return []uint64{0}
	}
	var all []uint64
	first, _ := slices.BinarySearch(l.swept, r.complete+1)
	if !stopped && !r.kept && first < len(l.swept) && l.swept[first] < s.epoch {
		all = append(all, 0)
	}
	at := func(n uint64) bool { return !stopped || strings.HasSuffix(s.after, "/"+paddedRevision(n)) }
	beyond := !stopped && "proposal_revision/"+r.id > s.after
	if !r.expired || s.epoch != l.swept[len(l.swept)-1] {
		least, most := l.present(r, s.epoch)
		if beyond {
			most = 0
		}
		all = append(all, numbers(least, most, at)...)
	}
	if beyond || r.kept || r.complete >= s.epoch {
		return all
	}
	// It reads up to the first expired revision, then all of them again.
	for _, n := range numbers(1, r.revisions, at) {
		all = append(all, n+r.revisions+1)
	}
	return all
}

func numbers(from, to uint64, valid func(uint64) bool) []uint64 {
	var all []uint64
	for n := from; n <= to; n++ {
		if valid(n) {
			all = append(all, n)
		}
	}
	return all
}

// present returns how many revisions were surely and possibly stored before an
// epoch.
func (l *timeline) present(r relic, epoch uint64) (uint64, uint64) {
	var least, most, n uint64
	for _, after := range r.after {
		n++
		if stored, found := l.storedBy(r.id, n); found && stored < epoch {
			least++
		}
		if after < epoch {
			most++
		}
	}
	return least, most
}

// repeated holds because only one Sweep can erase a proposal. It compares the
// Sweeps that surely ran without an unfinished withdrawal.
func (l *timeline) repeated(jobs []sweepRange, records, proposals []sweepable) bool {
	var bounds []uint64
	var open []uint64
	for _, epoch := range l.swept {
		if l.ownedAfter(epoch) > 0 || l.interrupted(epoch) {
			open = append(open, epoch)
			continue
		}
		bounds = append(bounds, l.sweepBound(epoch, records, proposals))
	}
	slices.Sort(bounds)
	slices.Reverse(bounds)
	var count int
	var steps, most uint64
	for _, r := range jobs {
		if n, _ := slices.BinarySearch(open, r.from); n < len(open) && open[n] <= r.to {
			continue
		}
		count++
		steps += r.version
	}
	if count > len(bounds) {
		return false
	}
	for _, bound := range bounds[:count] {
		most += bound
	}
	for _, r := range l.relics {
		if !r.kept {
			most += r.revisions + 1
		}
	}
	return steps <= most
}
