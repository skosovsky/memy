package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/internal/membershipproof"
)

func (i *inventory) checkLinks() error {
	edges := make(map[string]bool)
	receipts := make(map[string]bool)
	i.index()
	for k, doc := range i.docs {
		d := nested(doc, "data")
		var err error
		switch text(doc, "kind") {
		case kindProposal:
			err = i.checkProposal(k, d)
		case kindAcceptance:
			err = i.checkAcceptance(d)
		case kindRecord:
			err = i.checkRecord(k, d, edges)
		case kindOperation:
			err = i.checkOperation(k, d, receipts)
		default:
			err = i.checkMaintenance(k, text(doc, "kind"), d)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", text(doc, "kind"), err)
		}
	}
	for k := range i.input {
		if strings.HasPrefix(k, "edge/") && !i.deleted(k) && !edges[k] ||
			strings.HasPrefix(k, "record/") && !receipts[k] {
			return memy.ErrSchema
		}
	}
	if err := i.checkLedger(); err != nil {
		return err
	}
	if err := i.checkHistory(receipts); err != nil {
		return err
	}
	return i.checkEvents()
}

func (i *inventory) checkProposal(k string, d object) error {
	id, n := text(d, "id"), number(d, "revision")
	if n == 0 || number(d, kindEpoch) > number(i.get(kindEpoch), "value") {
		return memy.ErrSchema
	}
	if strings.HasPrefix(k, "proposal_revision/") {
		if text(d, "state") != stateProposed || number(i.get(key(kindProposal, id)), "revision") < n {
			return memy.ErrSchema
		}
		if n > 1 && i.get(revision("proposal_revision", id, n-1)) == nil {
			return memy.ErrSchema
		}
		return nil
	}
	if text(i.get(revision("proposal_revision", id, n)), "digest") != text(d, "digest") {
		return memy.ErrSchema
	}
	approval := i.get(key(kindAcceptance, id))
	switch text(d, "state") {
	case stateProposed:
		// Accept stores the approval and the state together.
		if number(approval, "proposal_revision") == n {
			return memy.ErrSchema
		}
	case stateAccepted:
		if approval == nil {
			return memy.ErrSchema
		}
	case "rejected":
	default:
		// Expiry is computed on reading and never stored.
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) checkAcceptance(d object) error {
	p := i.get(key(kindProposal, text(d, "proposal_id")))
	if p == nil || number(p, "revision") < number(d, "proposal_revision") {
		return memy.ErrSchema
	}
	hist := i.get(revision("proposal_revision", text(d, "proposal_id"), number(d, "proposal_revision")))
	if text(hist, "digest") != text(d, "digest") {
		return memy.ErrSchema
	}
	if text(p, "state") == stateAccepted && text(p, "digest") != text(d, "digest") {
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) checkRecord(k string, r object, edges map[string]bool) error {
	id, n := text(r, "id"), number(r, "revision")
	if n == 0 || i.get(kindEpoch) == nil || !validTime(text(r, fieldRecordedAt)) {
		return memy.ErrSchema
	}
	if strings.HasPrefix(k, "head/") {
		if text(r, "state") == stateRevoked {
			if n < 2 || !i.deleted(revision(kindRecord, id, n-1)) || r[fieldLineage] != nil || r["transitions"] != nil {
				return memy.ErrSchema
			}
			return nil
		}
		if hash(i.get(revision(kindRecord, id, n))) != hash(r) {
			return memy.ErrSchema
		}
		return nil
	}
	head := i.get(key("head", id))
	if number(head, "revision") < n || text(head, "state") == stateRevoked {
		return memy.ErrSchema
	}
	p := nested(r, kindProposal)
	if err := i.proposal(p); err != nil {
		return err
	}
	if !reviewed(r) || text(p, "state") != stateAccepted || text(r, "state") == stateRevoked {
		return memy.ErrSchema
	}
	if !i.reviewedProposal(p) {
		return memy.ErrSchema
	}
	if !i.decisions(r) {
		return memy.ErrSchema
	}
	if err := i.history(r); err != nil {
		return err
	}
	return i.memberships(r, edges)
}

// Cleanup can erase a proposal shared with a forgotten record. The embedded
// snapshot has already matched its own digest. The approval key always remains.
func (i *inventory) reviewedProposal(p object) bool {
	source := revision(proposalRevision, text(p, "id"), number(p, "revision"))
	return i.input[key(kindAcceptance, text(p, "id"))] != nil &&
		(i.deleted(source) || text(i.get(source), "digest") == text(p, "digest"))
}

func (i *inventory) deleted(k string) bool { return i.input[k] != nil && i.input[k].data == nil }

func refKey(ref object) string {
	return revision(kindRecord, text(ref, "record_id"), number(ref, "revision"))
}

func (i *inventory) history(r object) error {
	at, err := time.Parse(time.RFC3339Nano, text(r, fieldRecordedAt))
	if err != nil || at.IsZero() {
		return memy.ErrSchema
	}
	if n := number(r, "revision"); n > 1 {
		prior := i.get(revision(kindRecord, text(r, "id"), n-1))
		prev, parseErr := time.Parse(time.RFC3339Nano, text(prior, fieldRecordedAt))
		if parseErr != nil || !at.After(prev) {
			return memy.ErrSchema
		}
	}
	for _, v := range items(r, fieldLineage) {
		ref, _ := v.(object)
		if i.get(refKey(ref)) == nil {
			return memy.ErrSchema
		}
	}
	for _, v := range items(nested(r, "reconciliation"), "related") {
		ref, _ := v.(object)
		if i.get(refKey(ref)) == nil && !i.deleted(refKey(ref)) {
			return memy.ErrSchema
		}
	}
	state := text(r, "initial_state")
	for _, v := range items(r, "transitions") {
		change, _ := v.(object)
		when, parseErr := time.Parse(time.RFC3339Nano, text(change, "at"))
		if parseErr != nil || !when.After(at) || state == stateSuperseded || !i.decided(r, change) {
			return memy.ErrSchema
		}
		state, at = text(change, "state"), when
	}
	if state != text(r, "state") {
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) memberships(r object, edges map[string]bool) error {
	id, n := text(r, "id"), number(r, "revision")
	var bindings []membershipproof.Binding
	seen := make(map[string]bool)
	add := func(relation, match string) {
		if !seen[relation+":"+match] {
			seen[relation+":"+match] = true
			bindings = append(
				bindings,
				membershipproof.Binding{
					Scope:    i.scope.Key(),
					RecordID: id,
					Revision: n,
					Relation: relation,
					MatchID:  match,
				},
			)
		}
	}
	for _, v := range items(nested(r, kindProposal), "sources") {
		src, _ := v.(object)
		add(kindSource, text(src, "id"))
	}
	for _, v := range items(r, fieldLineage) {
		ref, _ := v.(object)
		add(fieldLineage, text(ref, "record_id"))
	}
	_, proofs := membershipproof.Build(bindings)
	for j, b := range bindings {
		forward := fmt.Sprintf("%s/%s/%020d", key("edge/"+b.Relation, b.MatchID), hash(id), n)
		reverse := fmt.Sprintf("%s/%s/%s/%020d", key("edge/record", id), b.Relation, hash(b.MatchID), n)
		m := i.get(forward)
		if m == nil || hash(m) != hash(i.get(reverse)) || text(m, "relation") != b.Relation ||
			text(m, "match_id") != b.MatchID ||
			refKey(nested(m, "ref")) != revision(kindRecord, id, n) ||
			hash(nested(m, "proof")) != hash(proofs[j]) {
			return memy.ErrSchema
		}
		edges[forward], edges[reverse] = true, true
	}
	return nil
}

func (i *inventory) checkOperation(k string, d object, receipts map[string]bool) error {
	if text(d, "action") == "forget" && i.docs["purge/"+strings.TrimPrefix(k, "operation/")] == nil {
		return memy.ErrSchema
	}
	if text(d, "action") != "commit" {
		return nil
	}
	receipt := nested(d, "receipt")
	vis := nested(receipt, "visibility")
	rk := refKey(receipt)
	if key(kindOperation, text(receipt, "operation_id")) != k || refKey(vis) != rk ||
		hash(nested(vis, "scope")) != hash(i.scope) ||
		i.input[rk] == nil ||
		receipts[rk] {
		return memy.ErrSchema
	}
	receipts[rk] = true
	i.report.Receipts[hash(text(receipt, "operation_id"))] = hash(receipt)
	return nil
}

func (i *inventory) checkMaintenance(k, kind string, d object) error {
	op := text(d, "operation_id")
	switch kind {
	case kindPurge:
		batch := nested(d, "batch")
		op = text(batch, "operation_id")
		if text(i.get(key(kindOperation, op)), "action") != "forget" || i.get(key("purge_job", op)) == nil ||
			number(batch, kindEpoch) > number(i.get(kindEpoch), "value") {
			return memy.ErrSchema
		}
		return i.checkPurge(d)
	case "purge-job":
		return i.checkQueue(op, d)
	case "purge-item", kindPurgeEvidence:
		if i.get(key("purge_job", op)) == nil || !strings.HasPrefix(k, key(purgeWork, op)+"/") {
			return memy.ErrSchema
		}
		if kind == kindPurgeEvidence {
			return i.checkEvidence(k, op, d)
		}
		if i.selected[k] != hash(d) {
			return memy.ErrSchema
		}
	case kindEpoch:
		if !validTime(text(d, fieldRecordedAt)) {
			return memy.ErrSchema
		}
	case kindRevocation:
		if number(d, kindEpoch) > number(i.get(kindEpoch), "value") {
			return memy.ErrSchema
		}
	}
	return nil
}

func (i *inventory) checkQueue(op string, d object) error {
	n := number(d, "queued")
	if n > uint64(len(i.docs)) || number(d, "next") != n+1 || number(d, "clean") != n+1 ||
		text(d, "part") != "history" ||
		i.get(key(kindPurge, op)) == nil {
		return memy.ErrSchema
	}
	seen := map[string]bool{}
	for j := uint64(1); j <= n; j++ {
		work := key(purgeWork, op) + "/"
		item := i.get(fmt.Sprintf("%squeue/%020d", work, j))
		id := text(item, "id")
		head := i.get(key("head", id))
		if seen[id] || text(head, "state") != stateRevoked || text(item, "kind") != kindRecord ||
			(number(head, "revision") != number(item, "revision")+1 && number(head, "revision") != number(item, "revision")) {
			return memy.ErrSchema
		}
		seen[id] = true
		if item == nil || hash(item) != hash(i.get(work+key("selected", text(item, "id")))) {
			return memy.ErrSchema
		}
	}

	return nil
}

func (i *inventory) index() {
	for k, doc := range i.docs {
		d := i.get(k)
		if strings.HasPrefix(k, "head/") {
			i.names["lineage/"+hash(text(d, "id"))] = text(d, "id")
		}
		if text(doc, "kind") == kindPurge {
			sel := nested(nested(d, "batch"), "selector")
			i.names[text(sel, "kind")+"/"+hash(text(sel, "id"))] = text(sel, "id")
		}
	}
	for k := range i.input {
		parts := strings.Split(k, "/")
		switch {
		case parts[0] == proposalRevision:
			i.reviews[parts[1]]++
		case parts[0] == kindEdge && parts[1] == kindRecord:
			i.bindings[parts[2]+"/"+parts[5]]++
			ref := parts[2] + "/" + parts[5] + "/" + parts[3]
			i.erasedInputs[ref] = append(i.erasedInputs[ref], parts[4])
		case parts[0] == purgeWork && parts[2] == purgeOrigins:
			// Erased records came from an approved proposal.
			i.marked[parts[1]] = i.marked[parts[1]] || i.input["acceptance/"+parts[3]] != nil
		case parts[0] == purgeWork && parts[2] == "queue":
			n, err := strconv.ParseUint(parts[3], 10, 64)
			item := i.get(k)
			if err == nil && n > 0 && n <= number(i.get("purge_job/"+parts[1]), "queued") {
				i.selected[k] = hash(item)
				i.selected[purgeWork+"/"+parts[1]+"/"+key("selected", text(item, "id"))] = hash(item)
			}
		}
	}
}
