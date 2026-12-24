package main

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// sighting is what a surviving record remembers about an erased one: the
// revision it was compared with, or the decision that changed it.
type sighting struct {
	at       time.Time
	epoch    uint64
	revision uint64
	created  bool
	closed   bool
	// The decision left the revision inactive.
	ended bool
	state string
}

// sight rebuilds the visible part of every erased record. Each decision had one
// time and one mode, and a comparison always met the current revision.
func (i *inventory) sight(l *timeline) bool {
	decided := map[time.Time]string{}
	touched := map[string]uint64{}
	for k, doc := range i.docs {
		if text(doc, "kind") != kindRecord || strings.HasPrefix(k, "head/") {
			continue
		}
		if !i.sightDecisions(l, i.get(k), decided) {
			return false
		}
		i.sightRelated(l, i.get(k), touched)
	}
	for at := range decided {
		l.decided = append(l.decided, at)
	}
	slices.SortFunc(l.decided, time.Time.Compare)
	for _, e := range l.events {
		if decided[e.at.UTC()] != "" {
			return false
		}
	}
	l.touched = touched
	for id, seen := range l.sightings {
		if !coherent(seen, moment(i.get("head/"+id), fieldRecordedAt)) {
			return false
		}
	}
	return true
}

func (i *inventory) sightDecisions(l *timeline, r object, decided map[time.Time]string) bool {
	for _, v := range items(r, "transitions") {
		change, _ := v.(object)
		ref := nested(change, "decision")
		k, at := refKey(ref), moment(change, "at")
		if !i.deleted(k) {
			continue
		}
		if old, taken := decided[at]; taken && old != k {
			return false
		}
		decided[at] = k
		l.see(ref, sighting{
			at: at, epoch: l.epochAt(at), revision: 0,
			created: true, closed: false, ended: text(change, "state") == stateConflicted, state: text(change, "state"),
		})
	}
	return true
}

func (i *inventory) sightRelated(l *timeline, r object, touched map[string]uint64) {
	policy := nested(r, "reconciliation")
	mode := text(policy, "mode")
	for _, v := range items(policy, "related") {
		ref, _ := v.(object)
		k := refKey(ref)
		if !i.deleted(k) {
			continue
		}
		closed := mode == modeSupersede
		if closed || mode == modeConflict {
			touched[k]++
		}
		l.see(ref, sighting{
			at: moment(r, fieldRecordedAt), epoch: number(nested(r, kindProposal), kindEpoch),
			revision: 0, created: false, closed: closed, ended: closed || mode == modeConflict, state: "",
		})
	}
}

func moment(d object, field string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, text(d, field))
	return at.UTC()
}

func (l *timeline) see(ref object, s sighting) {
	id := hash(text(ref, "record_id"))
	s.revision = number(ref, "revision")
	l.sightings[id] = append(l.sightings[id], s)
}

func coherent(seen []sighting, end time.Time) bool {
	slices.SortFunc(seen, func(a, b sighting) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.revision, b.revision))
	})
	var last sighting
	var closed uint64
	for _, s := range seen {
		if !s.at.Before(end) || (s.at.Equal(last.at) && s.revision != last.revision) {
			return false
		}
		if s.created && last.created && s.at.Equal(last.at) {
			if s != last {
				return false
			}
			continue
		}
		if s.revision < last.revision || (s.created && s.revision == last.revision) ||
			(!s.created && s.revision <= closed) {
			return false
		}
		if s.closed {
			closed = s.revision
		}
		last = s
	}
	return true
}

// born returns the highest epoch in which an erased revision could be stored.
func (l *timeline) born(id string, n, end uint64) uint64 {
	for _, s := range l.sightings[id] {
		if s.revision >= n {
			end = min(end, s.epoch)
		}
	}
	return end
}
