package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/internal/membershipproof"
	"github.com/skosovsky/memy/internal/purgebatch"
)

func decodeAs[T any](d object) (T, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		var zero T
		return zero, err
	}
	return (memy.JSONCodec[T]{}).Decode(raw)
}

func encodedJSON(value string) bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != value {
		return false
	}
	_, err = (memy.JSONCodec[any]{}).Decode(raw)
	return err == nil
}

// All numeric document fields in the pinned contract are unsigned integers.
// JSON Schema also considers 1.0 an integer, but Go's typed decoder rejects it.
func integers(value any) bool {
	switch x := value.(type) {
	case json.Number:
		n, err := x.Int64()
		return err == nil && n >= 0 && x.String() != "-0"
	case object:
		for _, v := range x {
			if !integers(v) {
				return false
			}
		}
	case []any:
		for _, v := range x {
			if !integers(v) {
				return false
			}
		}
	}
	return true
}

// validTime has no upper bound: a host clock that ran ahead leaves later dates,
// and v0.4.2 never moves the scope clock back.
func validTime(value string) bool {
	t, err := time.Parse(time.RFC3339Nano, value)
	return err == nil && !t.IsZero()
}

func reviewed(r object) bool {
	policy, err := decodeAs[memy.Reconciliation](nested(r, "reconciliation"))
	unchanged := r["transitions"] == nil
	if err != nil || unchanged != (len(items(r, "transitions")) == 0) || policy.Basis == "" ||
		!purgebatch.ValidID(policy.PolicyVersion) ||
		(policy.Mode != memy.Append && len(policy.Related) == 0) ||
		(policy.Mode == memy.Conflict) != (text(r, "initial_state") == stateConflicted) {
		return false
	}
	seen := map[string]bool{}
	for _, ref := range policy.Related {
		if seen[ref.RecordID] {
			return false
		}
		seen[ref.RecordID] = true
	}
	// Only a duplicate adds its related revisions to the reviewed inputs.
	want := items(nested(r, kindProposal), fieldLineage)
	if policy.Mode == memy.Duplicate {
		want = slices.Clone(want)
		for _, ref := range items(nested(r, "reconciliation"), "related") {
			if !slices.ContainsFunc(want, func(v any) bool { return hash(v) == hash(ref) }) {
				want = append(want, ref)
			}
		}
	}
	return slices.EqualFunc(items(r, fieldLineage), want, func(a, b any) bool { return hash(a) == hash(b) })
}

func (i *inventory) checkEvidence(k, op string, d object) error {
	ref := nested(d, "ref")
	id := fmt.Sprintf("%s/%020d", hash(text(ref, "record_id")), number(ref, "revision"))
	if !i.evidenceBinding(op, ref, text(d, "root")) {
		return memy.ErrSchema
	}
	if k != key(purgeWork, op)+"/"+key("evidence", id) || !i.deleted(refKey(ref)) {
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) checkPurge(d object) error {
	receipt, err := decodeAs[memy.PurgeReceipt](d)
	if err != nil || purgebatch.Validate(receipt.Batch) != nil || !validTime(text(d, "revoked_at")) {
		return memy.ErrSchema
	}
	seen := map[string]bool{}
	for _, sink := range receipt.Sinks {
		if seen[sink.Name] || !purgebatch.ValidID(sink.Name) || !sink.Acknowledged || sink.ErrorCode != "" {
			return memy.ErrSchema
		}
		seen[sink.Name] = true
	}
	batch := receipt.Batch
	job := i.get(key("purge_job", batch.OperationID))
	count := uint64(len(batch.Records))
	n := number(job, "queued")
	if count > n {
		return memy.ErrSchema
	}
	for j, id := range batch.Records {
		item := i.get(fmt.Sprintf("%s/queue/%020d", key(purgeWork, batch.OperationID), n-count+1+uint64(j)))
		if text(item, "id") != id {
			return memy.ErrSchema
		}
	}
	return nil
}

type ledger struct{ latest, count uint64 }

func (i *inventory) checkLedger() error {
	entries := map[string]ledger{}
	epochs := map[uint64]bool{}
	var releases, sweeps uint64
	for _, doc := range i.docs {
		d := nested(doc, "data")
		var epoch uint64
		switch text(doc, "kind") {
		case kindPurge:
			batch := nested(d, "batch")
			sel := nested(batch, "selector")
			epoch = number(batch, kindEpoch)
			k := key(kindRevocation, text(sel, "kind")+"/"+text(sel, "id"))
			entry := entries[k]
			entries[k] = ledger{max(epoch, entry.latest), entry.count + 1}
		case kindSweepJob:
			sweeps++
			continue
		case kindOperation:
			if text(d, "action") != "reintroduce" {
				continue
			}
			releases++
			epoch = number(d, kindEpoch)
		default:
			continue
		}
		if epoch == 0 || epoch > number(i.get(kindEpoch), "value") || epochs[epoch] {
			return memy.ErrSchema
		}
		epochs[epoch] = true
	}
	if sweeps+uint64(len(epochs)) != number(i.get(kindEpoch), "value") {
		return memy.ErrSchema
	}
	return i.compareLedger(entries, releases)
}

func (i *inventory) compareLedger(entries map[string]ledger, releases uint64) error {
	for k := range i.input {
		if strings.HasPrefix(k, "revocation/") && entries[k].count == 0 {
			return memy.ErrSchema
		}
	}
	for k, entry := range entries {
		row := i.input[k]
		if row == nil || row.version < entry.count || row.version-entry.count > releases {
			return memy.ErrSchema
		}
		releases -= row.version - entry.count
		if row.data == nil {
			if row.version == entry.count || entry.latest >= number(i.get(kindEpoch), "value") {
				return memy.ErrSchema
			}
		} else if number(i.get(k), kindEpoch) != entry.latest {
			return memy.ErrSchema
		}
	}
	if releases != 0 {
		return memy.ErrSchema
	}
	return nil
}

// A single source leaves enough information to reconstruct the original binding.
// Multi-member tombstones retain hashes only, without the original ordering.
func (i *inventory) evidenceBinding(op string, ref object, root string) bool {
	id, n := text(ref, "record_id"), number(ref, "revision")
	if i.get(key(purgeWork, op)+"/"+key("selected", id)) == nil {
		return false
	}
	sel := nested(nested(i.get(key(kindPurge, op)), "batch"), "selector")
	prefix := key("edge/record", id) + "/"
	suffix := fmt.Sprintf("/%020d", n)
	count := i.bindings[hash(id)+suffix]
	if count != 1 {
		return count > 1 && i.knownRoot(id, n, root)
	}
	source := text(sel, "id")
	if text(sel, "kind") != kindSource || !i.deleted(prefix+key(kindSource, source)+suffix) {
		return false
	}
	expected, _ := membershipproof.Build(
		[]membershipproof.Binding{
			{Scope: i.scope.Key(), RecordID: id, Revision: n, Relation: kindSource, MatchID: source},
		},
	)
	return root == expected
}

// knownRoot repeats a root when the IDs of all inputs are still stored: sources
// in selectors, records in heads. The order inside each group is lost, so small
// groups are tried in every order and larger ones cannot be compared.
func (i *inventory) knownRoot(id string, n uint64, root string) bool {
	groups := map[string][]string{}
	prefix := key("edge/record", id) + "/"
	for _, relation := range []string{kindSource, fieldLineage} {
		for _, match := range i.erasedInputs[hash(id)+"/"+paddedRevision(n)+"/"+relation] {
			name, found := i.names[relation+"/"+match]
			if !found || !i.deleted(prefix+relation+"/"+match+"/"+paddedRevision(n)) {
				return true
			}
			groups[relation] = append(groups[relation], name)
		}
		if len(groups[relation]) > maximumOrdered {
			return true
		}
	}
	return slices.ContainsFunc(orders(groups[kindSource]), func(sources []string) bool {
		return slices.ContainsFunc(orders(groups[fieldLineage]), func(lineage []string) bool {
			bindings := i.bind(id, n, kindSource, sources)
			expected, _ := membershipproof.Build(append(bindings, i.bind(id, n, fieldLineage, lineage)...))
			return expected == root
		})
	})
}

const maximumOrdered = 3

func (i *inventory) bind(id string, n uint64, relation string, names []string) []membershipproof.Binding {
	var all []membershipproof.Binding
	for _, name := range names {
		all = append(all, membershipproof.Binding{
			Scope: i.scope.Key(), RecordID: id, Revision: n, Relation: relation, MatchID: name,
		})
	}
	return all
}

func orders(names []string) [][]string {
	if len(names) == 0 {
		return [][]string{nil}
	}
	var all [][]string
	for n, first := range names {
		rest := slices.Concat(names[:n], names[n+1:])
		for _, order := range orders(rest) {
			all = append(all, append([]string{first}, order...))
		}
	}
	return all
}
