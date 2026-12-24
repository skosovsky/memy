package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/skosovsky/memy"
)

func (i *inventory) checkHistory(receipts map[string]bool) error {
	creators := map[string]bool{}
	for k, doc := range i.docs {
		if text(doc, "kind") == kindOperation && (i.input[k].version != 1 || !i.addCreators(i.get(k), creators)) {
			return memy.ErrSchema
		}
	}
	for k, r := range i.input {
		if !i.consistentRow(k, r, creators) {
			return fmt.Errorf("history %s: %w", hash(k), memy.ErrSchema)
		}
	}
	expected := number(i.get(kindEpoch), "value") + uint64(len(receipts))
	if !i.versionIs(kindEpoch, expected) {
		return memy.ErrSchema
	}
	if !i.deletedSources() {
		return memy.ErrSchema
	}
	return i.checkWithdrawals()
}

func (i *inventory) versionIs(k string, n uint64) bool {
	r := i.input[k]
	if r == nil {
		return n == 0
	}
	return r.version == n
}

func (i *inventory) addCreators(d object, seen map[string]bool) bool {
	action, refs := text(d, "action"), items(d, "proposals")
	if (action == "remember" || action == "revise") && len(refs) != 1 {
		return false
	}
	for _, v := range refs {
		ref, _ := v.(object)
		n := number(ref, "revision")
		k := revision("proposal_revision", text(ref, "id"), n)
		if n == 0 || (action == "revise") != (n > 1) || i.input[k] == nil || seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}

func (i *inventory) consistentRow(k string, r *row, creators map[string]bool) bool {
	parts := strings.Split(k, "/")
	dead := r.data == nil
	if dead && r.version < 2 {
		return false
	}
	switch parts[0] {
	case kindEdge:
		return i.edgePair(parts, dead, r.version)
	case proposalRevision:
		current := "proposal/" + parts[1]
		return creators[k] && i.contiguous(parts) && i.input[current] != nil &&
			dead == i.deleted(current) && r.version <= 2 && (dead || r.version == 1)
	case kindProposal:
		return creators["proposal_revision/"+parts[1]+"/00000000000000000001"] &&
			i.proposalVersion(parts[1], i.get(k), r.version)
	case kindAcceptance:
		return !dead || i.deleted("proposal/"+parts[1])
	case kindRecord:
		if dead {
			return i.deletedRecord(parts)
		}
		return r.version == 1+uint64(len(items(i.get(k), "transitions")))
	case "head":
		return i.headHistory(i.get(k), r.version)
	case purgeWork:
		if parts[2] == purgeOrigins {
			return r.version == 2 && i.deleted("proposal/"+parts[3]) && i.docs["purge_job/"+parts[1]] != nil
		}
		return r.version == 1
	}
	return true
}

func (i *inventory) contiguous(parts []string) bool {
	n, err := strconv.ParseUint(parts[2], 10, 64)
	return err == nil && n > 0 && n <= i.reviews[parts[1]]
}

func (i *inventory) edgePair(p []string, dead bool, version uint64) bool {
	var other, record string
	if p[1] == "record" {
		other = strings.Join([]string{kindEdge, p[3], p[4], p[2], p[5]}, "/")
		record = "record/" + p[2] + "/" + p[5]
	} else {
		other = strings.Join([]string{kindEdge, "record", p[3], p[1], p[2], p[4]}, "/")
		record = "record/" + p[3] + "/" + p[4]
	}
	return i.versionIs(other, version) && i.deleted(other) == dead &&
		((!dead && version == 1) || (dead && version == 2 && i.deleted(record)))
}

// revokedVersions compares the writes left in the CAS of an erased history.
// Transitions decided by other records touch both the revision and the head.
func (i *inventory) revokedVersions(id string, n, version uint64, commits uint64) bool {
	if version < n || commits < n-1 || version-n > commits-(n-1) {
		return false
	}
	external := version - n
	var transitions, own uint64
	for j := uint64(1); j < n; j++ {
		r := i.input[revision(kindRecord, id, j)]
		if r == nil || r.data != nil || r.version < 2 {
			return false
		}
		transitions += r.version - 2
		// The next revision may have changed this one without another head write.
		if j < n-1 && r.version > 2 {
			own++
		}
	}
	return transitions >= external && transitions-external <= own
}

func (i *inventory) deletedRecord(parts []string) bool {
	head := i.get("head/" + parts[1])
	return text(head, "state") == stateRevoked && parts[2] < fmt.Sprintf("%020d", number(head, "revision"))
}

func (i *inventory) headHistory(head object, version uint64) bool {
	n, id := number(head, "revision"), text(head, "id")
	if n > uint64(len(i.input)) || version < n {
		return false
	}
	if text(head, "state") == stateRevoked {
		return i.revokedVersions(id, n, version, uint64(len(i.report.Receipts)))
	}
	expected := n
	for j := uint64(1); j <= n; j++ {
		for _, v := range items(i.get(revision(kindRecord, id, j)), "transitions") {
			change, _ := v.(object)
			if text(nested(change, "decision"), "record_id") != id {
				expected++
			}
		}
	}
	return version == expected
}

func recordKey(r object) string { return revision(kindRecord, text(r, "id"), number(r, "revision")) }

func matchesDecision(r, decision, change object) bool {
	policy := nested(decision, "reconciliation")
	mode := text(policy, "mode")
	state := text(change, "state")
	matches := mode == modeSupersede && state == stateSuperseded || mode == modeConflict && state == stateConflicted
	if !matches {
		return false
	}
	for _, v := range items(policy, "related") {
		ref, _ := v.(object)
		if refKey(ref) == recordKey(r) {
			return true
		}
	}
	return false
}

func (i *inventory) decisions(r object) bool {
	policy := nested(r, "reconciliation")
	lineage := map[string]bool{}
	for _, v := range items(r, fieldLineage) {
		ref, _ := v.(object)
		if text(ref, "record_id") == text(r, "id") || !earlier(i.get(refKey(ref)), r) {
			return false
		}
		lineage[refKey(ref)] = true
	}
	for _, v := range items(policy, "related") {
		ref, _ := v.(object)
		if !i.relation(r, ref, text(policy, "mode"), lineage) {
			return false
		}
	}
	return true
}

func (i *inventory) relation(r, ref object, mode string, lineage map[string]bool) bool {
	// Forget may erase a compared revision without revoking the survivor.
	// A duplicate depends on it through lineage and cannot survive.
	if i.deleted(refKey(ref)) && mode != "duplicate" {
		return true
	}
	prior := i.get(refKey(ref))
	if !earlier(prior, r) {
		return false
	}
	for _, v := range items(prior, "transitions") {
		change, _ := v.(object)
		if text(change, "state") == stateSuperseded && earlier(object{fieldRecordedAt: change["at"]}, r) {
			return false
		}
	}
	next := i.get(revision(kindRecord, text(ref, "record_id"), number(ref, "revision")+1))
	if next != nil && earlier(next, r) {
		return false
	}
	switch mode {
	case "duplicate":
		return lineage[refKey(ref)]
	case modeSupersede, modeConflict:
		return hasTransition(prior, r)
	}
	return true
}

// decided binds a transition to its decision. Forget keeps the transition on the
// surviving record but erases the decision, so only its tombstone and the
// withdrawal time can still be compared.
func (i *inventory) decided(r, change object) bool {
	ref := nested(change, "decision")
	at := object{fieldRecordedAt: change["at"]}
	if i.deleted(refKey(ref)) {
		state := text(change, "state")
		next := i.get(revision(kindRecord, text(r, "id"), number(r, "revision")+1))
		return (next == nil || earlier(at, next)) && (state == stateSuperseded || state == stateConflicted) &&
			text(ref, "record_id") != text(r, "id") &&
			earlier(at, i.get(key("head", text(ref, "record_id"))))
	}
	decision := i.get(refKey(ref))
	return matchesDecision(r, decision, change) && text(decision, fieldRecordedAt) == text(change, "at")
}

func earlier(a, b object) bool {
	first, err := time.Parse(time.RFC3339Nano, text(a, fieldRecordedAt))
	second, other := time.Parse(time.RFC3339Nano, text(b, fieldRecordedAt))
	return err == nil && other == nil && first.Before(second)
}

func hasTransition(prior, r object) bool {
	for _, v := range items(prior, "transitions") {
		change, _ := v.(object)
		if refKey(nested(change, "decision")) == recordKey(r) {
			return true
		}
	}
	return false
}

func (i *inventory) checkWithdrawals() error {
	clock, _ := time.Parse(time.RFC3339Nano, text(i.get(kindEpoch), fieldRecordedAt))
	retired := map[string]bool{}
	events := map[time.Time]bool{}
	var purges, sweeps uint64
	for k, doc := range i.docs {
		d := i.get(k)
		field := fieldRecordedAt
		switch text(doc, "kind") {
		case kindPurge:
			purges++
			field = "revoked_at"
			if !i.withdrawal(d, retired) {
				return memy.ErrSchema
			}
		case kindSweepJob:
			sweeps++
			continue
		case kindRecord:
			if strings.HasPrefix(k, "head/") {
				continue
			}
		default:
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, text(d, field))
		if err != nil || at.After(clock) || events[at.UTC()] {
			return memy.ErrSchema
		}
		events[at.UTC()] = true
	}
	for k := range i.docs {
		if strings.HasPrefix(k, "head/") && text(i.get(k), "state") == stateRevoked && !retired[k] {
			return memy.ErrSchema
		}
	}
	if !i.versionIs("active_purge", 2*purges) || !i.versionIs("active_sweep", 2*sweeps) {
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) withdrawal(d object, retired map[string]bool) bool {
	batch := nested(d, "batch")
	op := text(batch, "operation_id")
	n := number(i.get(key("purge_job", op)), "queued")
	erased, marked := false, i.marked[hash(op)]
	for j := uint64(1); j <= n; j++ {
		item := i.get(fmt.Sprintf("%s/queue/%020d", key(purgeWork, op), j))
		id := text(item, "id")
		k := key("head", id)
		head := i.get(k)
		if number(head, "revision") == number(item, "revision") {
			if !earlier(head, object{fieldRecordedAt: d["revoked_at"]}) {
				return false
			}
			continue
		}
		if retired[k] || text(head, fieldRecordedAt) != text(d, "revoked_at") {
			return false
		}
		retired[k], erased = true, true
	}
	// Erasing a revision always schedules its proposal for removal.
	return !erased || marked
}

// Every revision, approval, rejection and removal writes the proposal once. A
// revision can be rejected at most once, other states cannot follow a rejection.
func (i *inventory) proposalVersion(id string, d object, version uint64) bool {
	revisions := i.reviews[id]
	writes := revisions
	if a := i.input["acceptance/"+id]; a != nil {
		writes += a.version
		if a.data == nil {
			writes--
		}
	}
	rejections := revisions
	switch {
	case d == nil:
		writes++
	case text(d, "state") == "rejected":
		writes++
		rejections--
	default:
		rejections--
	}
	return version >= writes && version-writes <= rejections
}

func (i *inventory) deletedSources() bool {
	sources := map[string]bool{}
	for k := range i.input {
		if strings.HasPrefix(k, "edge/source/") && i.deleted(k) {
			parts := strings.Split(k, "/")
			sources["record/"+parts[3]+"/"+parts[4]] = true
		}
	}
	for k := range i.input {
		if strings.HasPrefix(k, "record/") && i.deleted(k) && !sources[k] {
			return false
		}
	}
	return true
}
