package main

import (
	"slices"
	"strconv"
	"strings"
)

type withdrawal struct {
	epoch uint64
	// Operation ID, selector kind, hashed selector ID and time.
	operation, kind, target, at string
	// The queued record of a record selector.
	item object
	// Revisions and proposals erased without a visible reason of their own.
	revisions, unowned uint64
	// The lowest epoch in which one of the erased revisions could be stored.
	first uint64
}

// survivors checks erased records against the withdrawals they outlived before
// their own. Content stored after such a withdrawal needs its reintroduction.
func (i *inventory) survivors(l *timeline) bool {
	ends := map[string]uint64{}
	for _, w := range l.withdrawals {
		ends[w.at] = w.epoch
	}
	for id, at := range l.retired {
		end := ends[at]
		if end == 0 {
			return false
		}
		for n := uint64(1); n < number(i.get("head/"+id), "revision"); n++ {
			born := l.born(id, n, end-1)
			if !l.require(key(kindRevocation, "scope/"), end, born) ||
				!l.require(key(kindRevocation, "subject/"+i.scope.Subject), end, born) ||
				!l.require(l.ledgers[kindRecord+"/"+id], end, born) || !i.outlived(l, id, n, end, born) {
				return false
			}
		}
	}
	return true
}

func (i *inventory) outlived(l *timeline, id string, n, end, born uint64) bool {
	for _, input := range l.inputs[id+"/"+paddedRevision(n)] {
		if input.relation == kindSource {
			if !l.require(l.ledgers[kindSource+"/"+input.match], end, born) {
				return false
			}
			continue
		}
		// A dependent record never outlives its input.
		head := i.get("head/" + input.match)
		if head == nil || input.match == id {
			return false
		}
		if text(head, "state") == stateRevoked &&
			moment(head, fieldRecordedAt).Before(moment(i.get("head/"+id), fieldRecordedAt)) {
			return false
		}
	}
	return true
}

func paddedRevision(n uint64) string {
	digits := strconv.FormatUint(n, 10)
	return strings.Repeat("0", revisionDigits-len(digits)) + digits
}

const revisionDigits = 20

// require records that the last withdrawal before end was lifted by born.
func (l *timeline) require(ledger string, end, born uint64) bool {
	var cut uint64
	for _, c := range l.withdrawn[ledger] {
		if c < end {
			cut = max(cut, c)
		}
	}
	if cut == 0 {
		return true
	}
	if l.permanent[ledger] || cut >= born {
		return false
	}
	k := lift{ledger: ledger, cut: cut}
	if old, found := l.required[k]; !found || born < old {
		l.required[k] = born
	}
	return true
}

// erasedProposals binds every erased proposal to operations that could have
// erased it: a marked withdrawal, or a Sweep that ran after its creation.
func (i *inventory) erasedProposals(l *timeline) bool {
	for k := range i.input {
		id, found := strings.CutPrefix(k, "proposal/")
		if found && i.deleted(k) && !i.erasedBy(l, id, i.reviews[id]) {
			return false
		}
	}
	for _, w := range l.withdrawals {
		if w.unowned > w.revisions {
			return false
		}
	}
	return true
}

func (i *inventory) erasedBy(l *timeline, id string, revisions uint64) bool {
	r, last := l.reviews[id], l.storedAfter(id, revisions)
	whole := []string{key(kindRevocation, "scope/"), key(kindRevocation, "subject/"+i.scope.Subject)}
	marks := l.markers[id]
	if len(marks) == 0 {
		l.expired += revisions + 2
		return slices.ContainsFunc(l.swept, func(epoch uint64) bool {
			born := epoch - 1
			if first, found := l.storedBy(id, 1); found {
				born = min(born, first)
			}
			return epoch > last && l.storable(whole[0], epoch, born) && l.storable(whole[1], epoch, born)
		})
	}
	for _, op := range marks {
		w := l.withdrawals[op]
		if w == nil || w.epoch <= last {
			return false
		}
		born := w.epoch - 1
		if first, found := l.storedBy(id, 1); found {
			born = min(born, first)
		}
		if !l.require(whole[0], w.epoch, born) || !l.require(whole[1], w.epoch, born) {
			return false
		}
	}
	for n, op := range marks {
		w := l.withdrawals[op]
		// The first withdrawal erases the proposal. Later ones mark it again
		// only through another record that it produced.
		if n > 0 || !w.selects(r, revisions) {
			w.unowned++
		}
	}
	return true
}

// storable reports whether content erased at one epoch could have been stored by
// an earlier one, after a lift of every withdrawal in between.
func (l *timeline) storable(ledger string, end, born uint64) bool {
	var cut uint64
	for _, c := range l.withdrawn[ledger] {
		if c < end {
			cut = max(cut, c)
		}
	}
	next, _ := slices.BinarySearch(l.readmits, cut+1)
	return cut == 0 || (next < len(l.readmits) && l.readmits[next] <= born)
}

// erasing returns how many revisions of a marked proposal the withdrawal had to
// erase. An earlier withdrawal or Sweep may have left none.
func (l *timeline) erasing(id string, op string, revisions uint64) uint64 {
	if l.markers[id][0] != op || (len(l.swept) > 0 && l.swept[0] < l.withdrawals[op].epoch) {
		return 0
	}
	return revisions
}

// selects reports whether the withdrawal may choose the proposal by its source
// or by an input that is erased and no longer known. A proposal known in full
// has live inputs, so it must have produced one of the erased revisions.
func (w *withdrawal) selects(r *review, revisions uint64) bool {
	known := r != nil && uint64(len(r.stages)) == revisions
	switch w.kind {
	case kindRecord:
		return !known && w.revisions > 0
	case kindSource:
		return !known || r.sources[w.target]
	}
	return true
}

// extracted checks proposals that one Extract stored in one transaction.
func (i *inventory) extracted(l *timeline) bool {
	for k, doc := range i.docs {
		if text(doc, "kind") == kindOperation && !l.oneExtract(items(i.get(k), "proposals")) {
			return false
		}
	}
	return true
}

func (l *timeline) oneExtract(proposals []any) bool {
	if len(proposals) > maximumExtract {
		return false
	}
	var first *stage
	for _, v := range proposals {
		ref, _ := v.(object)
		if !digestShape(text(ref, "id")) {
			return false
		}
		r := l.reviews[hash(text(ref, "id"))]
		if r == nil {
			continue
		}
		s, found := r.stages[number(ref, "revision")]
		if !found {
			continue
		}
		if first != nil && (first.epoch != s.epoch || first.extractor != s.extractor) {
			return false
		}
		first = &s
	}
	if first == nil || len(proposals) < 2 {
		return true
	}
	for _, v := range proposals {
		ref, _ := v.(object)
		l.extracts[hash(text(ref, "id"))] = first.epoch
	}
	return true
}

// v0.4.2 stores at most this many proposals in one Extract.
const maximumExtract = 256

func digestShape(id string) bool {
	return len(id) == len(hash("")) && strings.Trim(id, "0123456789abcdef") == ""
}
