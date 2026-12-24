package main

import (
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// stage is one proposal revision, seen as its own document or inside a record.
type stage struct {
	digest, created, extractor string
	epoch                      uint64
	// Input keys, joined to keep the type comparable.
	inputs string
	// Hashed source IDs in order.
	sources string
}

func (s stage) lineage() []string { return strings.Fields(s.inputs) }

type commit struct {
	revision uint64
	policy   string
	at       time.Time
}

type review struct {
	stages  map[uint64]stage
	sources map[string]bool
	commits []commit
}

// checkReviews compares all copies of every proposal, including those that
// survive only inside records.
func (i *inventory) checkReviews(l *timeline) bool {
	reviews := l.reviews
	for k, doc := range i.docs {
		d := i.get(k)
		p := d
		switch text(doc, "kind") {
		case kindProposal:
		case kindRecord:
			p = nested(d, kindProposal)
			if strings.HasPrefix(k, "head/") {
				continue
			}
		default:
			continue
		}
		if !l.stage(p) {
			return false
		}
		if text(doc, "kind") == kindRecord {
			at, _ := time.Parse(time.RFC3339Nano, text(d, fieldRecordedAt))
			r := reviews[hash(text(p, "id"))]
			r.commits = append(
				r.commits,
				commit{revision: number(p, "revision"), policy: text(d, "authority_policy_version"), at: at},
			)
		}
	}
	for id, r := range reviews {
		if !r.ordered() || !i.approved(id, r) {
			return false
		}
	}
	return true
}

// stage adds one copy of a proposal revision.
func (l *timeline) stage(p object) bool {
	id := hash(text(p, "id"))
	r := l.reviews[id]
	if r == nil {
		r = &review{stages: map[uint64]stage{}, sources: map[string]bool{}, commits: nil}
		l.reviews[id] = r
	}
	n := number(p, "revision")
	var inputs []string
	for _, v := range items(p, fieldLineage) {
		ref, _ := v.(object)
		inputs = append(inputs, refKey(ref))
	}
	var sources []string
	for _, v := range items(p, "sources") {
		src, _ := v.(object)
		sources = append(sources, hash(text(src, "id")))
	}
	slices.Sort(sources)
	s := stage{
		digest:    text(p, "digest"),
		created:   text(p, "created_at"),
		extractor: text(p, "extractor"),
		epoch: number(
			p,
			kindEpoch,
		),
		inputs:  strings.Join(inputs, " "),
		sources: strings.Join(slices.Compact(sources), " "),
	}
	if old, found := r.stages[n]; found && old != s {
		return false
	}
	r.stages[n] = s
	for _, id := range sources {
		r.sources[id] = true
	}
	return true
}

// ordered holds because Revise keeps the creation time, uses the current epoch
// and closes the previous revision for Commit.
func (r *review) ordered() bool {
	revisions := make([]uint64, 0, len(r.stages))
	for n := range r.stages {
		revisions = append(revisions, n)
	}
	slices.Sort(revisions)
	for j := 1; j < len(revisions); j++ {
		a, b := r.stages[revisions[j-1]], r.stages[revisions[j]]
		if a.epoch > b.epoch || a.created != b.created {
			return false
		}
	}
	slices.SortFunc(r.commits, func(a, b commit) int { return a.at.Compare(b.at) })
	return slices.IsSortedFunc(r.commits, func(a, b commit) int {
		if a.revision < b.revision {
			return -1
		}
		if a.revision > b.revision {
			return 1
		}
		return 0
	})
}

// approved counts the Accepts needed by the commits. The approval holds one
// revision and policy at a time, and each change of them is one write.
func (i *inventory) approved(id string, r *review) bool {
	k := "acceptance/" + id
	a := i.input[k]
	if a == nil {
		return len(r.commits) == 0
	}
	writes := a.version
	needed := r.commits
	if a.data == nil {
		writes--
	} else {
		d := i.get(k)
		last := commit{revision: number(d, "proposal_revision"), policy: text(d, "policy_version"), at: time.Time{}}
		if len(needed) > 0 && last.revision < needed[len(needed)-1].revision {
			return false
		}
		needed = append(slices.Clone(needed), last)
	}
	var changes uint64
	for j, c := range needed {
		if j == 0 || c.revision != needed[j-1].revision || c.policy != needed[j-1].policy {
			changes++
		}
	}
	return writes >= changes
}

// birth is the time in which known proposals could have been stored: after their
// inputs and earlier revisions, and before an input was replaced.
type birth struct{ from, to time.Time }

func (b birth) possible() bool { return b.to.After(b.from) }

func (i *inventory) birth(l *timeline, s stage) birth {
	b := birth{from: time.Time{}, to: time.Date(maximumYear, 1, 1, 0, 0, 0, 0, time.UTC)}
	for _, k := range s.lineage() {
		b = b.with(birth{from: moment(i.get(k), fieldRecordedAt), to: i.lifetime(l, k).at})
	}
	return b
}

func (b birth) with(other birth) birth {
	if other.from.After(b.from) {
		b.from = other.from
	}
	if other.to.Before(b.to) {
		b.to = other.to
	}
	return b
}

// born finds when all known proposal revisions were stored. One Extract stores
// its proposals at once.
func (i *inventory) born(l *timeline) bool {
	for _, r := range l.reviews {
		if !i.revisedInTime(l, r) {
			return false
		}
	}
	for k, doc := range i.docs {
		if text(doc, "kind") != kindOperation {
			continue
		}
		all := l.partners(i.get(k))
		if len(all) < 2 {
			continue
		}
		b := i.together(l, all)
		if !b.possible() {
			return false
		}
		epoch := all[0].stages[1].epoch
		l.births[epoch] = append(l.births[epoch], b)
	}
	return true
}

// partners returns the proposals that an operation created and whose first
// revision is known.
func (l *timeline) partners(operation object) []*review {
	var all []*review
	for _, v := range items(operation, "proposals") {
		ref, _ := v.(object)
		r := l.reviews[hash(text(ref, "id"))]
		if r == nil || number(ref, "revision") != 1 {
			continue
		}
		if _, known := r.stages[1]; known {
			all = append(all, r)
		}
	}
	return all
}

// together is the time in which one Extract could have stored proposals. It came
// before all their later revisions and commits.
func (i *inventory) together(l *timeline, all []*review) birth {
	b := i.birth(l, stage{digest: "", created: "", extractor: "", epoch: 0, inputs: "", sources: ""})
	for _, r := range all {
		for n, s := range r.stages {
			known := i.birth(l, s)
			if n > 1 {
				known.from = time.Time{}
			}
			b = b.with(known)
		}
		for _, c := range r.commits {
			b = b.with(birth{from: time.Time{}, to: c.at})
		}
	}
	return b
}

// revisedInTime holds because Revise ends the commits of earlier revisions.
func (i *inventory) revisedInTime(l *timeline, r *review) bool {
	var last time.Time
	for _, n := range slices.Sorted(maps.Keys(r.stages)) {
		s := r.stages[n]
		b := i.birth(l, s)
		if last.After(b.from) {
			b.from = last
		}
		if !b.possible() {
			return false
		}
		l.births[s.epoch] = append(l.births[s.epoch], b)
		last = b.from
		for _, c := range r.commits {
			if c.revision == n && c.at.After(last) {
				last = c.at
			}
		}
	}
	return true
}

// Stored times are RFC 3339 and end before this year.
const maximumYear = 10000

// lifetime ends when a revision or any of its inputs stops being current and
// active. New work can depend on it only before that.
type lifetime struct {
	at    time.Time
	epoch uint64
}

func (a lifetime) until(b lifetime) lifetime {
	if b.at.Before(a.at) {
		a.at = b.at
	}
	a.epoch = min(a.epoch, b.epoch)
	return a
}

func (i *inventory) lifetime(l *timeline, k string) lifetime {
	if known, found := l.lifetimes[k]; found {
		return known
	}
	r := i.get(k)
	if r == nil || text(r, "initial_state") != "active" {
		return lifetime{at: time.Time{}, epoch: 0}
	}
	end := lifetime{at: time.Date(maximumYear, 1, 1, 0, 0, 0, 0, time.UTC), epoch: math.MaxUint64}
	if next := i.get(revision(kindRecord, text(r, "id"), number(r, "revision")+1)); next != nil {
		at, _ := time.Parse(time.RFC3339Nano, text(next, fieldRecordedAt))
		end = end.until(lifetime{at: at, epoch: number(nested(next, kindProposal), kindEpoch)})
	}
	if changes := items(r, "transitions"); len(changes) > 0 {
		change, _ := changes[0].(object)
		at, _ := time.Parse(time.RFC3339Nano, text(change, "at"))
		end = end.until(lifetime{at: at, epoch: l.epochAt(at)})
	}
	for _, v := range items(r, fieldLineage) {
		ref, _ := v.(object)
		end = end.until(i.lifetime(l, refKey(ref)))
	}
	l.lifetimes[k] = end
	return end
}

// epochAt returns the highest epoch possible at a time.
func (l *timeline) epochAt(at time.Time) uint64 {
	n, _ := slices.BinarySearchFunc(l.events, at, func(e event, t time.Time) int { return e.at.Compare(t) })
	if n == len(l.events) {
		return math.MaxUint64
	}
	if e := l.events[n]; e.forget {
		return e.epoch - 1
	}
	return l.events[n].epoch
}

// epochSince returns the lowest epoch possible after a time.
func (l *timeline) epochSince(at time.Time) uint64 {
	n, found := slices.BinarySearchFunc(l.events, at, func(e event, t time.Time) int { return e.at.Compare(t) })
	if found {
		n++
	}
	if n == 0 {
		return 0
	}
	return l.events[n-1].epoch
}

// dependable reports whether every input was still current after the decision of
// the record itself.
func (i *inventory) dependable(l *timeline, r object) bool {
	at, _ := time.Parse(time.RFC3339Nano, text(r, fieldRecordedAt))
	for _, v := range items(r, fieldLineage) {
		ref, _ := v.(object)
		if !i.lifetime(l, refKey(ref)).at.After(at) {
			return false
		}
	}
	return true
}

// inputs holds because Forget erases every proposal derived from its records.
func (i *inventory) inputs(l *timeline, p object) bool {
	epoch := number(p, kindEpoch)
	for _, v := range items(p, fieldLineage) {
		ref, _ := v.(object)
		k := refKey(ref)
		input := i.get(k)
		if input == nil || number(nested(input, kindProposal), kindEpoch) > epoch || i.lifetime(l, k).epoch < epoch {
			return false
		}
	}
	return true
}
