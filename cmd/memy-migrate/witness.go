package main

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
)

// newReplay collects what the stored rows say about every write. It gives up on
// numbers that no small scope has.
func (i *inventory) newReplay(l *timeline) (*replay, bool) {
	r := &replay{
		l:         l,
		slots:     nil,
		owners:    nil,
		origins:   nil,
		jobs:      nil,
		steps:     nil,
		seen:      nil,
		ends:      nil,
		clock:     moment(i.get(kindEpoch), fieldRecordedAt),
		copies:    0,
		available: map[string][]span{},
		groups:    nil,
		lifted:    nil,
		fixed:     map[string]uint64{},
		policies:  map[string]uint32{anyPolicy: 0},
		inputs:    nil,
		wanted:    nil,
	}
	owners, valid := i.replayOwners(r)
	if !valid {
		return nil, false
	}
	r.replaySeen(owners)
	origins, valid := i.replayOrigins(r)
	if !valid {
		return nil, false
	}
	for k, doc := range byKey(i.docs) {
		if text(doc, "kind") == kindSweepJob {
			own := l.started[k]
			r.jobs = append(r.jobs, passJob{
				version: i.input[k].version,
				owned:   own.to - own.from,
				epoch:   own.from,
				read:    l.consumed(own.from, own.to-own.from),
				after:   text(i.get(k), "after"),
				at:      -1,
			})
		}
	}
	slices.SortFunc(r.jobs, func(a, b passJob) int {
		return cmp.Or(cmp.Compare(a.version, b.version), cmp.Compare(a.after, b.after), cmp.Compare(a.epoch, b.epoch))
	})
	i.replayGroups(r, origins)
	for _, g := range r.groups {
		i.available(r, g.live)
	}
	if !i.replaySelectors(r) {
		return nil, false
	}
	i.replaySteps(r, owners, origins)
	for id := range byKey(l.dependents) {
		input, found := strings.CutPrefix(id, fieldLineage+"/")
		if !found || l.retired[input] != "" {
			continue
		}
		for _, s := range l.spans[input] {
			r.ends = append(r.ends, death{at: s.to, id: input})
		}
	}
	for id, spans := range byKey(r.available) {
		for _, s := range spans {
			r.ends = append(r.ends, death{at: s.to, id: id})
		}
	}
	r.relate()
	r.want()
	return r, true
}

// want finds what the records of each proposal depend on.
func (r *replay) want() {
	for _, s := range r.slots {
		for _, id := range s.live {
			if !slices.Contains(r.inputs, id) {
				r.inputs = append(r.inputs, id)
			}
		}
	}
	for _, origin := range r.origins {
		r.wanted = append(r.wanted, r.wantedBy(origin))
	}
}

func (r *replay) wantedBy(origin source) []bool {
	wanted := make([]bool, r.width())
	for _, s := range r.slots {
		if !slices.Contains(origin.marks, r.owners[s.owner].op) {
			continue
		}
		for _, owner := range s.erased {
			for _, n := range r.owners[owner].slots {
				wanted[n] = true
			}
		}
		for _, id := range s.live {
			wanted[r.input(id)] = true
		}
	}
	return wanted
}

// relate finds the writes that no erased row can notice and the last ones that
// can erase a proposal.
func (r *replay) relate() {
	for n := range r.jobs {
		for o, origin := range r.origins {
			if strings.HasPrefix(r.jobs[n].after, "proposal_revision/"+origin.id+"/") {
				r.jobs[n].at = o
			}
		}
	}
	for n, s := range r.steps {
		for o := range r.origins {
			origin := &r.origins[o]
			// A Sweep reads proposals after its own withdrawals.
			if s.kind == stepSweep || s.owned ||
				(s.kind == stepForget && slices.Contains(origin.marks, hash(s.forget.operation))) {
				origin.end = n
			}
		}
		// Later writes need time before the next known one.
		next := r.clock
		if m := slices.IndexFunc(r.steps[n+1:], func(s step) bool { return !s.at.IsZero() }); m >= 0 {
			next = r.steps[n+1+m].at
		}
		if m := slices.IndexFunc(
			r.seen,
			func(d decision) bool { return d.at.After(s.at) },
		); m >= 0 &&
			r.seen[m].at.Before(next) {
			next = r.seen[m].at
		}
		roomy := next.Sub(s.at) > 2*replayedWrites
		r.steps[n].quiet = s.kind == stepCommit && roomy && len(s.refs) == 0 && s.origin < 0 && s.group < 0 &&
			!slices.ContainsFunc(r.ends, func(d death) bool { return d.at.Equal(s.at) }) &&
			!slices.ContainsFunc(r.groups, func(g extraction) bool { return g.until.Equal(s.at) })
	}
}

// replayOwners returns the positions of erased records and their revisions.
func (i *inventory) replayOwners(r *replay) (map[string]int, bool) {
	l := r.l
	ids := make([]string, 0, len(l.retired))
	for id := range l.retired {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	positions := map[string]int{}
	for n, id := range ids {
		positions[id] = n
	}
	ends := map[string]*withdrawal{}
	for _, w := range byKey(l.withdrawals) {
		ends[w.at] = w
	}
	for n, id := range ids {
		w := ends[l.retired[id]]
		o := owner{slots: nil, epoch: w.epoch, op: hash(w.operation), own: 0}
		var changes uint64
		revisions := uint64(len(l.spans[id]))
		for j := uint64(1); j <= revisions; j++ {
			inputs := l.inputs[id+"/"+paddedRevision(j)]
			s := slot{owner: n, erased: nil, live: nil, lineage: nil, sources: "", changes: 0, seen: -1, tag: 0}
			s.sources, s.lineage = contentOf(inputs)
			for input := range byKey(s.lineage) {
				if at, dead := positions[input]; dead {
					s.erased = append(s.erased, at)
				} else {
					s.live = append(s.live, input)
				}
			}
			hidden := i.input["record/"+id+"/"+paddedRevision(j)].version - 2
			changes += hidden
			if changes >= math.MaxUint8 {
				return nil, false
			}
			s.changes = small(hidden)
			o.slots = append(o.slots, len(r.slots))
			r.slots = append(r.slots, s)
			r.slots[len(r.slots)-1].tag = small(uint64(len(r.slots)))
		}
		own := changes - (i.input["head/"+id].version - revisions - 1)
		if own > changes {
			return nil, false
		}
		o.own = small(own)
		r.owners = append(r.owners, o)
	}
	return positions, true
}

func (r *replay) replaySeen(owners map[string]int) {
	known := map[int]bool{}
	for id, n := range byKey(owners) {
		for _, s := range r.l.sightings[id] {
			if at := r.owners[n].slots[s.revision-1]; s.created && !known[at] {
				known[at] = true
				r.seen = append(r.seen, decision{at: s.at, slot: at, state: s.state})
			}
		}
	}
	slices.SortFunc(r.seen, func(a, b decision) int { return a.at.Compare(b.at) })
	for n, d := range r.seen {
		r.slots[d.slot].seen = n
	}
}

func (i *inventory) replayOrigins(r *replay) (map[string]int, bool) {
	positions := map[string]int{}
	relics := slices.Clone(r.l.relics)
	slices.SortFunc(relics, func(a, b relic) int { return cmp.Compare(a.id, b.id) })
	for n, relic := range relics {
		o := source{
			id: relic.id, stages: map[uint64]stage{}, epochs: map[uint64]uint64{}, last: small(relic.revisions),
			accepted: 0, marks: r.l.markers[relic.id], group: -1, end: 0,
		}
		if len(o.marks) > replayedMarks {
			return nil, false
		}
		if a := i.input["acceptance/"+relic.id]; a != nil {
			o.accepted = uint32(min(a.version-1, math.MaxUint32))
		}
		if known := r.l.reviews[relic.id]; known != nil {
			for n, s := range known.stages {
				o.stages[n], o.epochs[n] = s, s.epoch
			}
		}
		if epoch, found := r.l.extracts[relic.id]; found {
			o.epochs[1] = epoch
		}
		positions[relic.id] = n
		r.origins = append(r.origins, o)
	}
	return positions, true
}

func (i *inventory) replaySteps(r *replay, owners, origins map[string]int) {
	l := r.l
	for k, doc := range byKey(i.docs) {
		if text(doc, "kind") == kindRecord && strings.HasPrefix(k, "record/") {
			r.steps = append(r.steps, i.replayCommit(r, i.get(k), owners, origins))
		}
	}
	for _, w := range byKey(l.withdrawals) {
		at, _ := time.Parse(time.RFC3339Nano, w.at)
		s := plainStep(stepForget, w.epoch)
		s.at, s.forget, s.owned = at.UTC(), w, l.ownedEpochs[w.epoch]
		s.version = i.input[key("purge_job", w.operation)].version
		batch := nested(i.get(key(kindPurge, w.operation)), "batch")
		s.base = i.purgeCalls(
			l,
			w.operation,
			number(i.get(key("purge_job", w.operation)), "queued"),
			number(batch, "chunk"),
		)
		r.steps = append(r.steps, s)
	}
	for _, epoch := range slices.Compact(slices.Clone(l.readmits)) {
		r.steps = append(r.steps, plainStep(stepReadmit, epoch))
	}
	for _, epoch := range l.swept {
		r.steps = append(r.steps, plainStep(stepSweep, epoch))
	}
	needs := map[uint64][]string{}
	for k := range byKey(i.docs) {
		if strings.HasPrefix(k, "proposal_revision/") {
			d := i.get(k)
			needs[number(d, kindEpoch)] = append(needs[number(d, kindEpoch)], sourceIDs(d)...)
		}
	}
	slices.SortFunc(r.steps, func(a, b step) int {
		// The commits of an epoch follow the write that started it.
		order := func(s step) int { return max(1, int(stepReadmit-s.kind)) }
		return cmp.Or(cmp.Compare(a.epoch, b.epoch), cmp.Compare(order(a), order(b)), a.at.Compare(b.at))
	})
	for n := range r.steps {
		s := &r.steps[n]
		s.records, s.proposals = before(l.stored, s.epoch), before(l.proposed, s.epoch)
		if s.kind != stepCommit {
			s.needs, s.proposed = needs[s.epoch]
			slices.Sort(s.needs)
			s.needs = slices.Compact(s.needs)
		}
		for _, p := range l.proposed[:s.proposals] {
			s.last = max(s.last, p.key)
		}
	}
}

// small keeps a number in one byte of a state. Larger ones are over the limits.
func small(n uint64) byte { return byte(min(n, math.MaxUint8)) }

func plainStep(kind stepKind, epoch uint64) step {
	return step{
		kind:      kind,
		at:        time.Time{},
		epoch:     epoch,
		refs:      nil,
		origin:    -1,
		revision:  0,
		policy:    "",
		group:     -1,
		sources:   nil,
		record:    "",
		proposed:  false,
		needs:     nil,
		forget:    nil,
		version:   0,
		base:      0,
		owned:     false,
		records:   0,
		proposals: 0,
		last:      "",
		quiet:     false,
	}
}

func (i *inventory) replayCommit(r *replay, d object, owners, origins map[string]int) step {
	p := nested(d, kindProposal)
	s := plainStep(stepCommit, number(p, kindEpoch))
	s.at = moment(d, fieldRecordedAt)
	if at, dead := origins[hash(text(p, "id"))]; dead {
		s.origin, s.revision = at, small(number(p, "revision"))
	}
	s.policy = text(d, "authority_policy_version")
	if _, known := r.policies[s.policy]; s.origin >= 0 && !known {
		r.policies[s.policy] = uint32(min(len(r.policies), math.MaxUint32))
	}
	s.sources, s.record = sourceIDs(p), hash(text(d, "id"))
	s.group = slices.IndexFunc(
		r.groups,
		func(g extraction) bool { return slices.Contains(g.partners, hash(text(p, "id"))) },
	)
	policy := nested(d, "reconciliation")
	mode := map[string]string{modeSupersede: stateSuperseded, modeConflict: stateConflicted}[text(policy, "mode")]
	for _, v := range items(policy, "related") {
		ref, _ := v.(object)
		if at, dead := owners[hash(text(ref, "record_id"))]; dead {
			s.refs = append(s.refs, touch{slot: r.owners[at].slots[number(ref, "revision")-1], mode: mode})
		}
	}
	return s
}

// sourceIDs returns the hashed sources of a proposal.
func sourceIDs(p object) []string {
	var ids []string
	for _, v := range items(p, "sources") {
		source, _ := v.(object)
		ids = append(ids, hash(text(source, "id")))
	}
	return ids
}

// replayGroups finds the erased proposals that one Extract stored with others.
func (i *inventory) replayGroups(r *replay, origins map[string]int) {
	for k, doc := range byKey(i.docs) {
		if text(doc, "kind") != kindOperation {
			continue
		}
		g := extraction{members: nil, partners: nil, live: nil, sources: nil, until: time.Time{}}
		var reviews []*review
		for _, v := range items(i.get(k), "proposals") {
			ref, _ := v.(object)
			id := hash(text(ref, "id"))
			g.partners = append(g.partners, id)
			if known := r.l.reviews[id]; known != nil {
				reviews = append(reviews, known)
				g.live = append(g.live, known.stages[1].lineage()...)
				g.sources = append(g.sources, strings.Fields(known.stages[1].sources)...)
			}
			if o, dead := origins[id]; dead {
				g.members = append(g.members, o)
			}
		}
		if len(g.partners) > 1 && len(g.members) > 0 {
			g.until = i.together(r.l, reviews).to
			for _, o := range g.members {
				r.origins[o].group = len(r.groups)
			}
			r.groups = append(r.groups, g)
		}
	}
}

func selectorID(kind, target string) string {
	if kind == kindSource {
		return kind + "/" + target
	}
	return kind
}

func (w *withdrawal) selectorID() string { return selectorID(w.kind, w.target) }

// replaySelectors separates the withdrawals that were never lifted. The row of a
// selector was written once for each withdrawal and each lift.
func (i *inventory) replaySelectors(r *replay) bool {
	first, times := map[string]*withdrawal{}, map[string]uint64{}
	for _, w := range byKey(r.l.withdrawals) {
		if w.kind == kindRecord {
			continue
		}
		id := w.selectorID()
		times[id]++
		if first[id] == nil || w.epoch < first[id].epoch {
			first[id] = w
		}
	}
	for id, w := range first {
		ledger := r.l.ledgers[w.kind+"/"+w.target]
		lifts, present := i.input[ledger].version-times[id], !i.deleted(ledger)
		if lifts == 0 && present {
			r.fixed[id] = w.epoch
			continue
		}
		if lifts >= math.MaxUint8 {
			return false
		}
		r.lifted = append(r.lifted, selector{id: id, withdrawn: present, lifts: small(lifts)})
	}
	slices.SortFunc(r.lifted, func(a, b selector) int { return cmp.Compare(a.id, b.id) })
	return len(r.lifted) <= replayedLifts
}

// available finds when input revisions were active.
func (i *inventory) available(r *replay, inputs []string) {
	for _, k := range inputs {
		id := strings.Split(k, "/")[1]
		if r.available[id] == nil {
			r.available[id] = i.liveSpans(r.l, id)
		}
	}
}
