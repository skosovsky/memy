package main

import (
	"cmp"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/skosovsky/memy"
)

type event struct {
	at     time.Time
	epoch  uint64
	forget bool
}

// timeline reconstructs what v0.4.2 must have written in order. A reintroduction
// has an epoch without a time, a Sweep leaves neither beyond the scope clock.
type timeline struct {
	events    []event
	withdrawn map[string][]uint64
	// The first epoch of surviving content under each lifted withdrawal.
	limits map[string]uint64
	// Record withdrawals cannot be lifted.
	permanent map[string]bool
	readmits  []uint64
	known     map[uint64]bool
	sweeps    uint64
	purges    uint64
	// Epochs left to Sweeps, and the steps they needed for erased proposals.
	swept   []uint64
	expired uint64
	// Erased records and proposals that maintenance could have read, and the
	// steps of erasing the latter.
	lost, read, erasure presence
	relics              []relic
	// Position in relics by the common prefix of the revision keys.
	placed map[string]int
	kept   map[string]bool
	// Erased edges by record, and by input with the withdrawal time.
	members, links map[string]uint64
	// Epochs of the withdrawals of each Sweep.
	started map[string]sweepRange
	// Times of erased decisions that survivors remember, in order.
	decided []time.Time
	// Stored revisions by epoch, epochs of withdrawals and of those that a
	// Sweep started.
	stored      []sweepable
	forgets     map[uint64]bool
	ownedEpochs map[uint64]bool
	// Ledger key by selector kind and hashed ID, and the lifts that erased
	// content proves.
	ledgers  map[string]string
	required map[lift]uint64
	// Withdrawals by hashed operation ID, and their marks by hashed proposal ID.
	withdrawals map[string]*withdrawal
	markers     map[string][]string
	marked      map[string][]string
	proposed    []sweepable
	sightings   map[string][]sighting
	reviews     map[string]*review
	proofs      map[string]bool
	proved      map[string]uint64
	// Erased inputs by hashed record ID and revision, and the reverse.
	inputs     map[string][]edge
	dependents map[string][]string
	// Withdrawal time by hashed record ID.
	retired   map[string]string
	lifetimes map[string]lifetime
	// Spans by hashed record ID, epochs of extracted proposals by hashed ID, and
	// erased revisions that Sweeps have read.
	// Revisions that cannot be the input of another one.
	barred   map[erased]map[erased]bool
	spans    map[string][]span
	extracts map[string]uint64
	remnants []remnant
	// Remnants by key, and what each Sweep must have read.
	stops    map[string][]remnant
	passages map[passage]found
	outcomes map[scan]outcome
	// More steps of a Sweep for its withdrawal of an epoch.
	overtaken map[uint64]uint64
	// Operations with an ID of a Sweep that are taken as those of the host.
	hosted map[string]bool
	// When surviving proposals of an epoch were stored.
	births map[uint64][]birth
	// Keys of proposal revisions that are still stored.
	live map[string]bool
	// Decisions about erased revisions that survivors explain, by key.
	touched map[string]uint64
}

type edge struct{ relation, match string }

type lift struct {
	ledger string
	cut    uint64
}

// hostedLimit limits the withdrawals that are tried as a Forget of the host.
const hostedLimit = 5

// checkEvents looks for a history of the scope. The ledger keeps one reason for
// each record, so after another withdrawal it no longer tells whether a Sweep
// started the earlier one or a host used the same operation ID.
func (i *inventory) checkEvents() error {
	line := i.timeline()
	unsure := i.unsure(line)
	err := i.checkTimeline(line)
	if err == nil {
		return nil
	}
	for n := 1; n < 1<<min(len(unsure), hostedLimit); n++ {
		line = i.timeline()
		for m, op := range unsure {
			line.hosted[op] = n&(1<<min(m, hostedLimit-1)) != 0
		}
		if i.checkTimeline(line) == nil {
			return nil
		}
	}
	return err
}

func (i *inventory) checkTimeline(line *timeline) error {
	for _, check := range []func(*timeline) bool{
		i.sight, i.ordered, i.checkReviews, i.settle, i.readable, i.undecided, i.survivors,
		i.extracted, i.erasedProposals, i.contents, i.started, i.weigh, i.sweptEpochs, i.creatable, i.born, i.replayed,
	} {
		if !check(line) {
			return memy.ErrSchema
		}
	}

	for k, doc := range i.docs {
		d := i.get(k)
		valid := true
		switch text(doc, "kind") {
		case kindRecord:
			p := nested(d, kindProposal)
			valid = strings.HasPrefix(k, "head/") ||
				(i.admitted(line, number(p, kindEpoch), text(d, "id"), p) && i.dependable(line, d))
		case kindProposal:
			valid = !strings.HasPrefix(k, "proposal_revision/") ||
				(i.admitted(line, number(d, kindEpoch), "", d) && i.inputs(line, d))
		case kindPurge:
			valid = i.purgeVersions(line, d) && i.explained(line, d)
		}
		if !valid {
			return fmt.Errorf("event %s: %w", hash(k), memy.ErrSchema)
		}
	}
	if !i.released(line) {
		return memy.ErrSchema
	}
	return nil
}

// byKey ranges over a map by key. The searches with a limit need the same order
// in every run, or they could stop at different places.
func byKey[V any](all map[string]V) iter.Seq2[string, V] {
	return func(yield func(string, V) bool) {
		for _, k := range slices.Sorted(maps.Keys(all)) {
			if !yield(k, all[k]) {
				return
			}
		}
	}
}

func (i *inventory) timeline() *timeline {
	line := &timeline{
		events:      nil,
		withdrawn:   map[string][]uint64{},
		limits:      map[string]uint64{},
		permanent:   map[string]bool{},
		readmits:    nil,
		known:       map[uint64]bool{},
		sweeps:      0,
		purges:      0,
		swept:       nil,
		expired:     0,
		lost:        presence{stored: nil, gone: nil},
		read:        presence{stored: nil, gone: nil},
		erasure:     presence{stored: nil, gone: nil},
		relics:      nil,
		placed:      map[string]int{},
		kept:        map[string]bool{},
		members:     map[string]uint64{},
		links:       map[string]uint64{},
		decided:     nil,
		started:     map[string]sweepRange{},
		stored:      nil,
		forgets:     map[uint64]bool{},
		ownedEpochs: map[uint64]bool{},
		ledgers:     map[string]string{},
		required:    map[lift]uint64{},
		withdrawals: map[string]*withdrawal{},
		markers:     map[string][]string{},
		marked:      map[string][]string{},
		proposed:    nil,
		sightings:   map[string][]sighting{},
		reviews:     map[string]*review{},
		proofs:      map[string]bool{},
		proved:      map[string]uint64{},
		inputs:      map[string][]edge{},
		dependents:  map[string][]string{},
		retired:     map[string]string{},
		lifetimes:   map[string]lifetime{},
		barred:      map[erased]map[erased]bool{},
		spans:       map[string][]span{},
		extracts:    map[string]uint64{},
		remnants:    nil,
		stops:       map[string][]remnant{},
		passages:    map[passage]found{},
		outcomes:    map[scan]outcome{},
		overtaken:   map[uint64]uint64{},
		hosted:      map[string]bool{},
		births:      map[uint64][]birth{},
		live:        map[string]bool{},
		touched:     nil,
	}
	for k, doc := range byKey(i.docs) {
		line.document(k, text(doc, "kind"), i.get(k))
	}
	for k := range byKey(i.input) {
		line.key(k, i.deleted(k))
	}
	for k, ids := range line.dependents {
		slices.Sort(ids)
		line.dependents[k] = slices.Compact(ids)
	}
	slices.SortFunc(line.events, func(a, b event) int { return a.at.Compare(b.at) })
	slices.Sort(line.readmits)
	line.stored, line.proposed = i.sweepables()
	for _, marks := range line.markers {
		slices.SortFunc(marks, func(a, b string) int { return cmp.Compare(line.epochOf(a), line.epochOf(b)) })
	}
	for n := uint64(1); n <= number(i.get(kindEpoch), "value"); n++ {
		if !line.known[n] {
			line.swept = append(line.swept, n)
		}
	}
	for _, w := range line.withdrawals {
		w.item = i.get(fmt.Sprintf("%s/queue/%020d", key(purgeWork, w.operation), 1))
	}
	times := map[string]*withdrawal{}
	for _, w := range line.withdrawals {
		times[w.at] = w
	}
	for id, at := range line.retired {
		if w := times[at]; w != nil {
			w.revisions += number(i.get("head/"+id), "revision") - 1
		}
	}
	return line
}

func (l *timeline) epochOf(op string) uint64 {
	if w := l.withdrawals[op]; w != nil {
		return w.epoch
	}
	return 0
}

// document adds what a stored document proves.
func (l *timeline) document(k, kind string, d object) {
	switch kind {
	case kindRecord:
		id, head := strings.CutPrefix(k, "head/")
		if !head {
			l.add(text(d, fieldRecordedAt), number(nested(d, kindProposal), kindEpoch), false)
		} else if text(d, "state") == stateRevoked {
			l.retired[id] = text(d, fieldRecordedAt)
		}
	case kindPurge:
		l.purges++
		batch := nested(d, "batch")
		epoch, sel := number(batch, kindEpoch), nested(batch, "selector")
		l.add(text(d, "revoked_at"), epoch, true)
		l.known[epoch] = true
		l.forgets[epoch] = true
		ledger := key(kindRevocation, text(sel, "kind")+"/"+text(sel, "id"))
		l.withdrawn[ledger] = append(l.withdrawn[ledger], epoch)
		target := hash(text(sel, "id"))
		l.permanent[ledger] = text(sel, "kind") == kindRecord
		l.ledgers[text(sel, "kind")+"/"+target] = ledger
		op := text(batch, "operation_id")
		l.withdrawals[hash(op)] = &withdrawal{
			epoch: epoch, operation: op, kind: text(sel, "kind"), target: target, at: text(d, "revoked_at"),
			item: nil, revisions: 0, unowned: 0, first: 0,
		}
	case kindOperation:
		if text(d, "action") == "reintroduce" {
			l.readmits = append(l.readmits, number(d, kindEpoch))
			l.known[number(d, kindEpoch)] = true
		}
	case kindSweepJob:
		l.sweeps++
	case kindPurgeEvidence:
		op, ref := hash(text(d, "operation_id")), nested(d, "ref")
		l.proofs[fmt.Sprintf("%s/%s/%020d", op, hash(text(ref, "record_id")), number(ref, "revision"))] = true
		l.proved[op]++
	}
}

// key adds what the presence of a row proves, erased or not.
func (l *timeline) key(k string, dead bool) {
	parts := strings.Split(k, "/")
	switch {
	case parts[0] == purgeWork && parts[2] == purgeOrigins:
		l.markers[parts[3]] = append(l.markers[parts[3]], parts[1])
		l.marked[parts[1]] = append(l.marked[parts[1]], parts[3])
	case parts[0] == kindEdge && parts[1] == kindRecord && dead:
		ref, input := parts[2]+"/"+parts[5], parts[3]+"/"+parts[4]
		l.inputs[ref] = append(l.inputs[ref], edge{relation: parts[3], match: parts[4]})
		l.dependents[input] = append(l.dependents[input], parts[2])
	}
}

func (l *timeline) add(value string, epoch uint64, forget bool) {
	at, _ := time.Parse(time.RFC3339Nano, value)
	l.events = append(l.events, event{at: at, epoch: epoch, forget: forget})
}

// ordered checks that time and epochs advance together and that the scope clock
// stopped at the last writer. Only a later Sweep may have moved it further.
func (i *inventory) ordered(l *timeline) bool {
	var last event
	for _, e := range l.events {
		if !e.at.After(last.at) || e.epoch < last.epoch || (e.forget && e.epoch == last.epoch) ||
			!l.room(last, e, false) {
			return false
		}
		last = e
	}
	epoch := i.get(kindEpoch)
	if epoch == nil {
		return len(l.events) == 0
	}
	clock, err := time.Parse(time.RFC3339Nano, text(epoch, fieldRecordedAt))
	if err != nil {
		return false
	}
	for n := number(epoch, "value"); n > last.epoch; n-- {
		if !l.known[n] {
			return clock.After(last.at) &&
				l.room(last, event{at: clock, epoch: number(epoch, "value"), forget: false}, true)
		}
	}
	return clock.Equal(last.at)
}

// admitted reports whether stored content could survive every completed Forget
// that selects it. Later content needs a reintroduction in between.
func (i *inventory) admitted(l *timeline, epoch uint64, id string, p object) bool {
	selectors := []string{"scope/", "subject/" + i.scope.Subject}
	if id != "" {
		selectors = append(selectors, "record/"+id)
	}
	for _, v := range items(p, "sources") {
		src, _ := v.(object)
		selectors = append(selectors, "source/"+text(src, "id"))
	}
	for _, s := range selectors {
		ledger := key(kindRevocation, s)
		var cut uint64
		if cuts := l.withdrawn[ledger]; len(cuts) > 0 {
			cut = slices.Max(cuts)
		}
		if cut == 0 {
			continue
		}
		next, _ := slices.BinarySearch(l.readmits, cut+1)
		if epoch < cut || !i.deleted(ledger) || next == len(l.readmits) || l.readmits[next] > epoch {
			return false
		}
		if limit, found := l.limits[ledger]; !found || epoch < limit {
			l.limits[ledger] = epoch
		}
	}
	return true
}

// Each chunk writes the job when prepared and when finished. The receipt adds
// one write for every participant.
func (i *inventory) purgeVersions(l *timeline, d object) bool {
	batch := nested(d, "batch")
	op, chunk := text(batch, "operation_id"), number(batch, "chunk")
	job := i.get(key("purge_job", op))
	queued, last := number(job, "queued"), uint64(len(items(batch, "records")))
	// Every chunk carries at least one record unless nothing was selected.
	if chunk == 0 || last > queued || (last == 0) != (queued == 0) ||
		(chunk == 1) != (last == queued) || chunk > queued-last+1 {
		return false
	}
	sinks := uint64(len(items(d, "sinks")))
	receipt, work := i.input[key(kindPurge, op)].version, i.input[key("purge_job", op)].version
	if work < 1+2*chunk || work > i.purgeBound(l, op, queued, chunk) || (sinks == 0 && receipt != work) {
		return false
	}
	return receipt >= work+chunk*(max(1, sinks)-1)
}
