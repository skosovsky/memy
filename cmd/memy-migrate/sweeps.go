package main

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// sweepable is a revision that is still stored and was present for every Sweep
// with a later epoch.
type sweepable struct {
	epoch uint64
	key   string
}

// sweepRange is a range of epochs for a Sweep with its stored version.
type sweepRange struct{ from, to, version uint64 }

// swept assigns every finished Sweep to one epoch without another writer. Each
// step stores the job once, reads one revision or closes one page, and does not
// depend on the request limit.
func (i *inventory) sweptEpochs(l *timeline) bool {
	i.recall(l)
	records, proposals := l.stored, l.proposed
	var ranges []sweepRange
	var spare uint64
	for k, doc := range i.docs {
		if text(doc, "kind") != kindSweepJob {
			continue
		}
		d := i.get(k)
		after := text(d, "after")
		if after != "" && (!strings.HasPrefix(after, "proposal_revision/") || i.input[after] == nil) {
			return false
		}
		r := sweepRange{from: 1, to: math.MaxUint64, version: 0}
		if p := i.get(after); p != nil {
			// The scope is closed until the Sweep ends.
			r.from = number(p, kindEpoch) + 1
		} else if after != "" {
			r = l.erasedPosition(r, after)
		}
		own := l.started[k]
		owned := own.to - own.from
		if owned > 0 {
			r.from, r.to = max(r.from, own.from), min(r.to, own.from)
		}
		version := i.input[k].version
		if version < 2+owned {
			return false
		}
		r = l.fit(r, version, owned, after, records, proposals)
		if r.from > r.to {
			return false
		}
		spare += version - owned - 2
		r.version = version
		ranges = append(ranges, r)
	}
	return l.assign(ranges, spare, records, proposals) && l.repeated(ranges, records, proposals)
}

// recall indexes everything that Sweeps must have read.
func (i *inventory) recall(l *timeline) {
	i.consume(l)
	l.remnants = i.remnants(l)
	for _, r := range l.remnants {
		if r.proposal {
			l.stops[r.key] = append(l.stops[r.key], r)
		}
	}
	for _, p := range l.proposed {
		l.live[p.key] = true
	}
}

// started finds all withdrawals of all Sweeps. They are needed before any Sweep
// can be placed.
func (i *inventory) started(l *timeline) bool {
	for k, doc := range i.docs {
		if text(doc, "kind") != kindSweepJob {
			continue
		}
		own, valid := i.ownSweep(l, text(i.get(k), "operation_id"))
		if !valid {
			return false
		}
		l.started[k] = own
	}
	return true
}

func (i *inventory) sweepables() ([]sweepable, []sweepable) {
	var records, proposals []sweepable
	for k := range i.docs {
		switch {
		case strings.HasPrefix(k, "record/"):
			records = append(records, sweepable{epoch: number(nested(i.get(k), kindProposal), kindEpoch), key: k})
		case strings.HasPrefix(k, "proposal_revision/"):
			proposals = append(proposals, sweepable{epoch: number(i.get(k), kindEpoch), key: k})
		}
	}
	compare := func(a, b sweepable) int {
		return cmp.Compare(a.epoch, b.epoch)
	}
	slices.SortFunc(records, compare)
	slices.SortFunc(proposals, compare)
	return records, proposals
}

// before counts revisions stored under an earlier epoch.
func before(all []sweepable, epoch uint64) uint64 {
	n, _ := slices.BinarySearchFunc(all, epoch, func(s sweepable, e uint64) int {
		if s.epoch < e {
			return -1
		}
		return 1
	})
	return uint64(len(all[:n]))
}

// erasedPosition uses what is still known of an erased proposal.
func (l *timeline) erasedPosition(r sweepRange, after string) sweepRange {
	parts := strings.Split(after, "/")
	n, _ := strconv.ParseUint(parts[2], 10, 64)
	r.from = l.storedAfter(parts[1], n) + 1
	if marks := l.markers[parts[1]]; len(marks) > 0 {
		r.to = l.withdrawals[marks[0]].epoch - 1
	}
	return r
}

// ownSweep finds the withdrawals that this Sweep started and returns its epoch
// and the last of theirs. Their identity is a
// digest of the Sweep and the expired record. The scope is closed to all other
// writers, so their epochs follow the Sweep without a gap, in scan order.
func (i *inventory) ownSweep(l *timeline, op string) (sweepRange, bool) {
	var owned []*withdrawal
	for _, w := range l.withdrawals {
		if i.namedBy(op, w) && !l.hosted[w.operation] && (i.replacedReason(w) || i.expiryReason(w)) {
			owned = append(owned, w)
		}
	}
	if len(owned) == 0 {
		return sweepRange{from: 0, to: 0, version: 0}, true
	}
	slices.SortFunc(owned, func(a, b *withdrawal) int { return cmp.Compare(a.epoch, b.epoch) })
	start := owned[0].epoch - 1
	end := start
	for n, w := range owned {
		end++
		if w.epoch != end || (n > 0 && w.target <= owned[n-1].target) {
			return sweepRange{from: 0, to: 0, version: 0}, false
		}
		l.ownedEpochs[w.epoch] = true
	}
	if before(l.proposed, start) != before(l.proposed, end) || before(l.stored, start) != before(l.stored, end) {
		return sweepRange{from: 0, to: 0, version: 0}, false
	}
	return sweepRange{from: start, to: end, version: 0}, !l.decidedBetween(owned[0].at, owned[len(owned)-1].at)
}

// decidedBetween finds decisions of erased records inside a closed scope.
func (l *timeline) decidedBetween(first, last string) bool {
	from, _ := time.Parse(time.RFC3339Nano, first)
	to, _ := time.Parse(time.RFC3339Nano, last)
	for _, seen := range l.sightings {
		for _, s := range seen {
			if s.created && s.at.After(from) && s.at.Before(to) {
				return true
			}
		}
	}
	return false
}

// namedBy reports whether a withdrawal has the operation ID that a Sweep gives
// its own.
func (i *inventory) namedBy(op string, w *withdrawal) bool {
	if w.kind != kindRecord || w.item == nil {
		return false
	}
	ref := object{"record_id": w.item["id"], "revision": w.item["revision"]}
	return w.operation == hash(object{"Pass": op, "Scope": i.scope, "Ref": ref})
}

// expiryReason checks the stored reason. A host could give the operation ID of a
// Sweep to a Forget with another reason.
func (i *inventory) expiryReason(w *withdrawal) bool {
	d := i.get(key(kindRevocation, kindRecord+"/"+text(w.item, "id")))
	return text(d, "reason_digest") == hash("retention expiry")
}

// replacedReason reports whether a later withdrawal of the record replaced it.
func (i *inventory) replacedReason(w *withdrawal) bool {
	return number(i.get(key(kindRevocation, kindRecord+"/"+text(w.item, "id"))), kindEpoch) != w.epoch
}

// unsure lists the withdrawals that may belong to a Sweep or to the host.
func (i *inventory) unsure(l *timeline) []string {
	var all []string
	for k, doc := range i.docs {
		if text(doc, "kind") != kindSweepJob {
			continue
		}
		op := text(i.get(k), "operation_id")
		for _, w := range l.withdrawals {
			if i.namedBy(op, w) && i.replacedReason(w) {
				all = append(all, w.operation)
			}
		}
	}
	slices.Sort(all)
	return all
}

// fit narrows the epochs by the stored version and the last scan position.
func (l *timeline) fit(r sweepRange, version, owned uint64, after string, records, proposals []sweepable) sweepRange {
	last := ""
	result := sweepRange{from: math.MaxUint64, to: 0, version: 0}
	next := 0
	for _, epoch := range l.swept {
		for ; next < len(proposals) && proposals[next].epoch < epoch; next++ {
			last = max(last, proposals[next].key)
		}
		erased, position := l.readBy(epoch, owned, after)
		least := 2 + owned + before(records, epoch) + before(proposals, epoch) + l.consumed(epoch, owned)
		if epoch < r.from || epoch > r.to || version < least+erased || after < max(last, position) {
			continue
		}
		place := scan{epoch: epoch, owned: owned, after: after, open: owned > 0 || l.interrupted(epoch)}
		if !l.possible(place, version-least) {
			continue
		}
		result.from, result.to = min(result.from, epoch), max(result.to, epoch)
	}
	return result
}

// consume counts what a Sweep read or continued for its own withdrawals, besides
// one step for each. It reads records in the order of their keys.
func (i *inventory) consume(l *timeline) {
	ends := map[string]*withdrawal{}
	for _, w := range l.withdrawals {
		if l.ownedEpochs[w.epoch] {
			ends[w.at] = w
			l.overtaken[w.epoch] = i.continued(w.operation) - 1
		}
	}
	for id, at := range l.retired {
		if w := ends[at]; w != nil && id < w.target {
			l.overtaken[w.epoch] += uint64(len(l.spans[id]))
		}
	}
}

// continued returns the fewest steps of a Sweep that complete its withdrawal. A
// step advances the cleanup at most once and then asks each participant at most
// once. The cleanup job is also written when it starts and after each chunk.
func (i *inventory) continued(op string) uint64 {
	receipt := i.get(key(kindPurge, op))
	chunks, sinks := number(nested(receipt, "batch"), "chunk"), uint64(max(1, len(items(receipt, "sinks"))))
	work, written := i.input[key("purge_job", op)].version, i.input[key(kindPurge, op)].version
	if chunks == 0 || work < 1+2*chunks || written < work {
		return 1
	}
	advances := work - 1 - chunks
	answers := written - 1 - advances
	return advances + max(chunks, (answers+sinks-1)/sinks) - chunks
}

func (l *timeline) consumed(epoch, owned uint64) uint64 {
	n := uint64(0)
	for w := epoch + 1; w <= epoch+owned; w++ {
		n += l.overtaken[w]
	}
	return n
}

// ownedAfter counts the withdrawals that the Sweep of this epoch started.
func (l *timeline) ownedAfter(epoch uint64) uint64 {
	n := uint64(0)
	for l.ownedEpochs[epoch+n+1] {
		n++
	}
	return n
}

// interrupted reports whether a Forget could still be running when the Sweep
// started. Retrying its participants writes the job without a limit.
func (l *timeline) interrupted(epoch uint64) bool {
	last := epoch - 1
	return l.forgets[last] && !l.ownedEpochs[last] &&
		before(l.proposed, last) == before(l.proposed, epoch) && before(l.stored, last) == before(l.stored, epoch)
}

// assign serves epochs in order and gives each to the Sweep that ends soonest.
func (l *timeline) assign(ranges []sweepRange, spare uint64, records, proposals []sweepable) bool {
	if len(ranges) != len(l.swept) {
		return false
	}
	slices.SortFunc(ranges, func(a, b sweepRange) int {
		return cmp.Compare(a.from, b.from)
	})
	used := l.expired
	for _, epoch := range l.swept {
		n, _ := l.readBy(epoch, l.ownedAfter(epoch), "")
		used += n + l.consumed(epoch, l.ownedAfter(epoch))
	}
	for _, r := range l.remnants {
		if r.proposal && r.gone == 0 {
			// The expired proposals already include their reading.
			used--
		}
	}
	var open []uint64
	next := 0
	for _, epoch := range l.swept {
		used += before(records, epoch) + before(proposals, epoch)
		for ; next < len(ranges) && ranges[next].from <= epoch; next++ {
			at, _ := slices.BinarySearch(open, ranges[next].to)
			open = slices.Insert(open, at, ranges[next].to)
		}
		if len(open) == 0 || open[0] < epoch {
			return false
		}
		open = open[1:]
	}
	return spare >= used
}
