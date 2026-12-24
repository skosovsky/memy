package main

import (
	"fmt"
	"slices"
)

// explained replays how v0.4.2 filled the queue: the selected heads in key
// order, then the dependents of each queued record. Erased edges keep enough to
// repeat this, because one Forget erases all revisions of a record together.
func (i *inventory) explained(l *timeline, d object) bool {
	batch := nested(d, "batch")
	op, at := text(batch, "operation_id"), text(d, "revoked_at")
	n := number(i.get(key("purge_job", op)), "queued")
	want := i.seeds(l, nested(batch, "selector"), d)
	queued := map[string]bool{}
	for _, id := range want {
		queued[id] = true
	}
	for j := 0; j < len(want); j++ {
		for _, id := range l.dependents["lineage/"+want[j]] {
			if l.retired[id] == at && !queued[id] {
				queued[id] = true
				want = append(want, id)
			}
		}
	}
	if uint64(len(want)) != n {
		return false
	}
	for j, id := range want {
		item := i.get(fmt.Sprintf("%s/queue/%020d", key(purgeWork, op), j+1))
		if hash(text(item, "id")) != id {
			return false
		}
	}
	return i.proven(l, batch, at, want, queued) && i.worked(l, batch, at, want)
}

func (i *inventory) seeds(l *timeline, sel, d object) []string {
	target := hash(text(sel, "id"))
	var seeds []string
	switch text(sel, "kind") {
	case kindRecord:
		if i.input["head/"+target] != nil {
			seeds = append(seeds, target)
		}
	case kindSource:
		for _, id := range l.dependents[kindSource+"/"+target] {
			if l.retired[id] == text(d, "revoked_at") {
				seeds = append(seeds, id)
			}
		}
	default:
		for id := range l.retired {
			// Heads erased earlier are queued again, later ones did not exist.
			if !earlier(object{fieldRecordedAt: d["revoked_at"]}, i.get("head/"+id)) {
				seeds = append(seeds, id)
			}
		}
		slices.Sort(seeds)
	}
	return seeds
}

// proven requires exactly one proof for every erased revision reached through
// the source or through a queued input.
func (i *inventory) proven(l *timeline, batch object, at string, ids []string, queued map[string]bool) bool {
	op, sel := hash(text(batch, "operation_id")), nested(batch, "selector")
	source := ""
	if text(sel, "kind") == kindSource {
		source = kindSource + "/" + hash(text(sel, "id"))
	}
	var proofs uint64
	for _, id := range ids {
		if l.retired[id] != at {
			continue
		}
		for n := uint64(1); n < number(i.get("head/"+id), "revision"); n++ {
			ref := fmt.Sprintf("%s/%020d", id, n)
			reached := slices.ContainsFunc(l.inputs[ref], func(input edge) bool {
				return input.relation == fieldLineage && queued[input.match] ||
					source != "" && input.relation+"/"+input.match == source
			})
			if reached != l.proofs[op+"/"+ref] {
				return false
			}
			if reached {
				proofs++
			}
		}
	}
	return proofs == l.proved[op]
}

// worked compares the writes with the least work of the pass. One transaction
// handles at most maximumWork rows, and every chunk ends its transaction.
func (i *inventory) worked(l *timeline, batch object, at string, ids []string) bool {
	op := text(batch, "operation_id")
	n, chunk := uint64(len(ids)), number(batch, "chunk")
	last := uint64(len(items(batch, "records")))
	work := i.recordWork(l, batch, at, ids)
	live := before(l.proposed, number(batch, kindEpoch))
	for _, id := range l.marked[hash(op)] {
		revisions := l.erasing(id, hash(op), i.reviews[id])
		live += revisions
		work += 1 + max(1, revisions)
	}
	work += max(1, live)
	writes := i.input[key("purge_job", op)].version
	// The start, one end per chunk, and one transaction for each later chunk.
	advances := writes - 1 - chunk - (chunk - 1)
	if writes < 2*chunk+1 || advances*maximumWork < work+min(1, n) {
		return false
	}
	first := min(maximumWork, advances*maximumWork-work)
	if chunk == 1 {
		return n <= first
	}
	return last <= maximumWork && n-last <= first+(chunk-2)*maximumWork
}

// recordWork covers the queue: finding, expanding and erasing its records, with
// one closing look for the next marked proposal.
func (i *inventory) recordWork(l *timeline, batch object, at string, ids []string) uint64 {
	work, seeds := uint64(1), uint64(0)
	kind := text(nested(batch, "selector"), "kind")
	target := edge{relation: kindSource, match: hash(text(nested(batch, "selector"), "id"))}
	dependents := map[string]uint64{}
	for _, id := range ids {
		var revisions, inputs uint64
		if l.retired[id] == at {
			revisions = number(i.get("head/"+id), "revision") - 1
		}
		for j := uint64(1); j <= revisions; j++ {
			for _, input := range l.inputs[id+"/"+paddedRevision(j)] {
				inputs++
				switch {
				case input == target:
					seeds++
				case input.relation == fieldLineage:
					dependents[input.match]++
				}
			}
		}
		work += max(1, revisions) + max(1, inputs) + 1
	}
	for _, id := range ids {
		work += max(1, dependents[id])
	}
	switch kind {
	case kindRecord:
		return work + 1
	case kindSource:
		return work + max(1, seeds)
	}
	return work + max(1, uint64(len(ids)))
}

const maximumWork = 1024
