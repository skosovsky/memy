//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/sqlite"
)

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func runOld(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
	cmd.Dir = dir
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return raw
}

func oldFixture(t *testing.T) (string, string, approval) {
	t.Helper()
	dir := t.TempDir()
	for src, name := range map[string]string{"module.txt": "go.mod", "sums.txt": "go.sum", "old.go.txt": "main.go"} {
		raw, err := os.ReadFile(filepath.Join("testdata", src))
		requireOK(t, err)
		requireOK(t, os.WriteFile(filepath.Join(dir, name), raw, 0600))
	}
	binary := filepath.Join(dir, "v042")
	runOld(t, dir, "go", "build", "-mod=readonly", "-o", binary, ".")
	src := filepath.Join(dir, "snapshot.db")
	raw := runOld(t, dir, binary, "seed", src)
	requireOK(t, os.WriteFile(filepath.Join(dir, "expected"), raw, 0600))
	sum, err := checksum(src)
	requireOK(t, err)
	a := approval{
		Owner:    "fixture",
		Snapshot: sum,
		Reviewed: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Stopped:  true,
		Resolved: true,
		Current:  true,
		Approved: true,
	}
	for _, name := range []string{"north", "south"} {
		a.Scopes = append(a.Scopes, memy.Scope{Tenant: name, Namespace: "notes", Subject: "person"})
	}
	return src, binary, a
}

// Every state the v0.4.2 public API can finish must be transferable, including
// survivors that still name a forgotten revision or an erased shared proposal.
func TestIntegrationValidHistories(t *testing.T) {
	t.Parallel()
	// Arrange
	dir := t.TempDir()
	for src, name := range map[string]string{"module.txt": "go.mod", "sums.txt": "go.sum", "histories.go.txt": "main.go"} {
		raw, err := os.ReadFile(filepath.Join("testdata", src))
		requireOK(t, err)
		requireOK(t, os.WriteFile(filepath.Join(dir, name), raw, 0600))
	}
	binary := filepath.Join(dir, "v042")
	runOld(t, dir, "go", "build", "-mod=readonly", "-o", binary, ".")
	names := strings.Fields(string(runOld(t, dir, binary, dir, "24")))
	if len(names) != 200 {
		t.Fatalf("histories=%d %v", len(names), names)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(dir, name+".db")
			a := historyApproval(t, src)

			// Act
			before, dryErr := migrate(t.Context(), src, "", a, nil)
			got, err := migrate(t.Context(), src, src+".v4", a, nil)

			// Assert
			if dryErr != nil || err != nil || !reflect.DeepEqual(before, got) {
				t.Fatalf("dry=%v write=%v", dryErr, err)
			}
			sum, err := checksum(src)
			requireOK(t, err)
			if sum != a.Snapshot {
				t.Fatal("changed source")
			}
		})
	}
	const recount = "; UPDATE memy_generations SET generation=(SELECT sum(version) FROM memy_values WHERE scope=memy_generations.scope)"
	const withdrawn = "UPDATE memy_values SET value=CAST(json_set(value,'$.data.revoked_at','%s') AS BLOB) WHERE key LIKE 'purge/%%' AND json_extract(value,'$.data.batch.epoch')=%d"
	const clock = "UPDATE memy_values SET value=CAST(json_set(value,'$.data.recorded_at','%s') AS BLOB) WHERE key='epoch'"
	const transition = "UPDATE memy_values SET value=CAST(json_set(value,'$.data.transitions[0].%s',%s) AS BLOB) WHERE json_array_length(value,'$.data.transitions')=1"
	for name, broken := range map[string]struct{ history, query string }{
		"late_transition":     {"conflict_forget", fmt.Sprintf(transition, "at", "'2025-12-31T00:00:00Z'")},
		"early_transition":    {"conflict_forget", fmt.Sprintf(transition, "at", "'2024-01-01T00:00:00Z'")},
		"unknown_decision":    {"conflict_forget", fmt.Sprintf(transition, "decision.record_id", "'never'")},
		"lost_related":        {"related_forget", "DELETE FROM memy_values WHERE key LIKE 'record/%' AND value IS NULL" + recount},
		"unknown_related":     {"related_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.reconciliation.related[0].record_id','never') AS BLOB) WHERE json_extract(value,'$.data.reconciliation.related') IS NOT NULL"},
		"forgotten_lineage":   {"related_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.lineage',json_extract(value,'$.data.reconciliation.related')) AS BLOB) WHERE json_extract(value,'$.data.reconciliation.related') IS NOT NULL"},
		"forgotten_duplicate": {"related_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.reconciliation.mode','duplicate') AS BLOB) WHERE json_extract(value,'$.data.reconciliation.related') IS NOT NULL"},
		"lost_shared":         {"shared_forget", "DELETE FROM memy_values WHERE key LIKE 'proposal_revision/%' AND value IS NULL" + recount},
		"lost_pending":        {"only_proposal", "UPDATE memy_values SET value=NULL,version=version+1 WHERE key LIKE 'proposal%'" + recount},
		"lost_unselected":     {"forget_missing", "UPDATE memy_values SET value=NULL,version=version+1 WHERE key LIKE 'proposal%' OR key LIKE 'acceptance/%'" + recount},
		"live_source":         {"forget_missing", retarget("source", "none", "source", "s")},
		"live_record":         {"forget_missing", retarget("record", "none", "record", "a")},
		"live_scope":          {"forget_missing", retarget("source", "none", "scope", "")},
		"unexplained_queue":   {"related_forget", retarget("record", "a", "record", "zzz")},
		"unexplained_source":  {"lineage_forget", retarget("source", "s", "source", "zzz")},
		"early_withdrawal":    {"forget_missing", fmt.Sprintf(withdrawn, "2025-01-01T00:00:00.5Z", 1)},
		"swapped_withdrawals": {"forget_missing", fmt.Sprintf(withdrawn, "2025-01-01T00:00:01.000000003Z", 1) + "; " + fmt.Sprintf(clock, "2025-01-01T00:00:01.000000003Z")},
		"advanced_clock":      {"forget_missing", fmt.Sprintf(clock, "2025-12-31T00:00:00Z")},
		"receipt_cas":         {"forget_missing", "UPDATE memy_values SET version=1 WHERE key LIKE 'purge/%'" + recount},
		"job_cas":             {"forget_missing", "UPDATE memy_values SET version=1 WHERE key LIKE 'purge_job/%'" + recount},
		"sweep_cas":           {"sweep_empty_twice", "UPDATE memy_values SET version=1 WHERE key LIKE 'sweep_job/%'" + recount},
		"lost_acceptance":     {"revise_after_commit", "DELETE FROM memy_values WHERE key LIKE 'acceptance/%'" + recount},
		"lost_tombstone":      {"shared_forget", "DELETE FROM memy_values WHERE key LIKE 'acceptance/%'" + recount},
		"empty_receipt":       {"related_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.batch.records',json('[]')) AS BLOB) WHERE key LIKE 'purge/%'"},
		"receipt_chunk":       {"related_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.batch.chunk',2) AS BLOB) WHERE key LIKE 'purge/%'"},
		"lost_approval":       {"related_forget", "DELETE FROM memy_values WHERE key LIKE 'acceptance/%' AND value IS NULL" + recount},
		"foreign_transition":  {"multi_source_forget", "UPDATE memy_values SET version=version+1 WHERE key LIKE 'head/%'" + recount},
		"sweep_high_cas":      {"sweep_empty_twice", "UPDATE memy_values SET version=5 WHERE key LIKE 'sweep_job/%'" + recount},
		"cleanup_high_cas":    {"related_forget", "UPDATE memy_values SET version=100 WHERE key LIKE 'purge/%' OR key LIKE 'purge_job/%'" + recount},
		"lost_origin":         {"related_forget", "DELETE FROM memy_values WHERE key LIKE 'purge_work/%/origins/%'" + recount},
		"acceptance_cas":      {"related_forget", "UPDATE memy_values SET version=9 WHERE key LIKE 'acceptance/%' AND value IS NULL" + recount},
		"record_cas":          {"related_forget", "UPDATE memy_values SET version=9 WHERE key LIKE 'record/%' AND value IS NULL" + recount},
		"revoked_cas":         {"related_forget", "UPDATE memy_values SET version=9 WHERE key LIKE 'head/%' AND json_extract(value,'$.data.state')='revoked'" + recount},
		"origin_cas":          {"related_forget", "UPDATE memy_values SET version=9 WHERE key LIKE 'purge_work/%/origins/%'" + recount},
		"proposal_low_cas":    {"related_forget", "UPDATE memy_values SET version=2 WHERE key LIKE 'proposal/%' AND value IS NULL" + recount},
		"job_high_cas":        {"related_forget", "UPDATE memy_values SET version=99 WHERE key LIKE 'purge_job/%'" + recount},
		"purge_cursor":        {"related_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.after','anything') AS BLOB) WHERE key LIKE 'purge_job/%'"},
		"sweep_position":      {"sweep_empty_twice", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.after','anything') AS BLOB) WHERE key LIKE 'sweep_job/%'"},
		"edited_snapshot":     {"shared_forget", "UPDATE memy_values SET value=CAST(json_set(value,'$.data.proposal.evidence','forged') AS BLOB) WHERE key LIKE 'head/%' OR key LIKE 'record/%'"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(dir, broken.history+".db")
			rejectChanged(t, src, historyApproval(t, src), broken.query, memy.ErrSchema)
		})
	}
	all := contradictions()
	maps.Copy(all, impossibleOrders())
	maps.Copy(all, impossibleRemains())
	maps.Copy(all, impossibleCommits())
	maps.Copy(all, impossibleCounts())
	maps.Copy(all, impossibleTogether())
	maps.Copy(all, impossibleKept())
	for name, broken := range all {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(dir, broken.history+".db")
			query := rewritten(t, src, broken.edit) + broken.query + recount
			switch broken.query {
			case withoutProposal:
				query = dropped(t, src, "remember-11") + recount
			case extractedInstead:
				query = replaced(t, src) + recount
			}
			// The decision must not depend on the order of a map.
			for range 4 {
				rejectChanged(t, src, historyApproval(t, src), query, memy.ErrSchema)
			}
		})
	}
}

// withoutProposal stands for the rows of the last proposal of a history.
const withoutProposal = "without proposal"

// extractedInstead makes the erased proposal of an Extract explain what another
// proposal did.
const extractedInstead = "extracted instead"

func replaced(t *testing.T, src string) string {
	t.Helper()
	from, to := proposalOf(t, src, "remember-101", 0), proposalOf(t, src, "ex", 1)
	return fmt.Sprintf("UPDATE memy_values SET key=replace(key,'%s','%s') WHERE key LIKE 'purge_work/%%/origins/%%'; "+
		"UPDATE memy_values SET version=version+1,value=NULL WHERE key='proposal/%s' OR key LIKE 'proposal_revision/%s/%%'; ",
		from, to, to, to) + dropped(t, src, "remember-101")
}

func proposalOf(t *testing.T, src, operation string, n int) string {
	t.Helper()
	db, err := connect(src, "mode=ro&immutable=1")
	requireOK(t, err)
	defer func() { requireOK(t, db.Close()) }()
	var id string
	requireOK(t, db.QueryRowContext(
		t.Context(),
		fmt.Sprintf("SELECT json_extract(value,'$.data.proposals[%d].id') FROM memy_values WHERE key=?", n),
		key("operation", operation),
	).Scan(&id))
	return hash(id)
}

// dropped deletes an operation and every row of the erased proposal it stored.
func dropped(t *testing.T, src, operation string) string {
	t.Helper()
	id := proposalOf(t, src, operation, 0)
	return fmt.Sprintf(
		"DELETE FROM memy_values WHERE key='%s' OR key LIKE '%%/%s' OR key LIKE 'proposal_revision/%s/%%'; ",
		key("operation", operation),
		id,
		id,
	)
}

type contradiction struct {
	history string
	edit    func(k string, d object)
	query   string
}

// contradictions hold for each document alone but not for the stored history.
func contradictions() map[string]contradiction {
	const set = "UPDATE memy_values SET value=CAST(json_set(value,'$.data.%s','%s') AS BLOB) WHERE key LIKE '%s'"
	erase := "WITH t(h) AS (SELECT substr(key,length('acceptance/')+1) FROM memy_values WHERE key LIKE 'acceptance/%' AND json_extract(value,'$.data.digest')=(SELECT json_extract(value,'$.data.proposal.digest') FROM memy_values WHERE key='" +
		key(
			"head",
			"a",
		) + "')) UPDATE memy_values SET value=NULL,version=version+1 WHERE key IN (SELECT 'proposal/'||h FROM t UNION SELECT 'acceptance/'||h FROM t UNION SELECT 'proposal_revision/'||h||'/00000000000000000001' FROM t)"
	lineage := func(_ string, d object) {
		p := d
		if nested(d, kindProposal) != nil {
			p = nested(d, kindProposal)
		}
		for _, r := range []object{d, p} {
			for _, v := range items(r, "lineage") {
				ref, _ := v.(object)
				ref["revision"] = json.Number("1")
			}
		}
	}
	stageEdit := func(n uint64, field string, value any) func(string, object) {
		return func(k string, d object) {
			if strings.HasPrefix(k, "proposal") && number(d, "revision") == n {
				d[field] = value
			}
		}
	}
	epochs := func(k string, d object) {
		stageEdit(1, kindEpoch, json.Number("1"))(k, d)
		stageEdit(2, kindEpoch, json.Number("0"))(k, d)
	}
	proof := "INSERT INTO memy_values(scope,key,version,value) SELECT scope,substr(key,1,length('purge_work/')+64)||'/" +
		key(
			"evidence",
			hash("a")+"/00000000000000000001",
		) +
		"',1,CAST(json_object('schema',3,'kind','purge-evidence','data',json_object('scope',json_extract(value,'$.data.scope')," +
		"'operation_id',json_extract(value,'$.data.operation_id'),'ref',json_object('record_id','a','revision',1),'root',printf('%064d',0))) AS BLOB) " +
		"FROM memy_values WHERE key LIKE 'purge_work/%/queue/%'"
	const rename = "UPDATE memy_values SET key=substr(key,1,length(key)-1)||'%d' WHERE key LIKE 'purge_work/%%/queue/%%%019d%d'; "
	swap := fmt.Sprintf(rename, 0, 0, 1) + fmt.Sprintf(rename, 1, 0, 2) + fmt.Sprintf(rename, 2, 0, 0)
	return map[string]contradiction{
		"lifted_withdrawal": {
			"repeated_forget",
			nil,
			"UPDATE memy_values SET value=NULL WHERE key LIKE 'revocation/%'",
		},
		"revived_withdrawal": {
			"released",
			nil,
			"UPDATE memy_values SET value=CAST(json_object('schema',3,'kind','revocation','data',json_object('selector',json_object('kind','source','id','s'),'epoch',1,'policy_version','v1','reason_digest',printf('%064d',0))) AS BLOB) WHERE key LIKE 'revocation/%'",
		},
		"stored_expiry":      {"only_proposal", nil, fmt.Sprintf(set, "state", "expired", "proposal/%")},
		"expired_approval":   {"conflict", nil, fmt.Sprintf(set, "state", "expired", "proposal/%")},
		"undone_approval":    {"revise", nil, fmt.Sprintf(set, "state", "proposed", "proposal/%")},
		"missing_approval":   {"two_approvals", nil, "UPDATE memy_values SET version=1 WHERE key LIKE 'acceptance/%'"},
		"related_superseded": {"append_after_supersede", relatedTo("b"), ""},
		"lineage_replaced":   {"lineage_second", lineage, ""},
		"lost_proof": {
			"two_dependents",
			nil,
			"DELETE FROM memy_values WHERE key=(SELECT max(key) FROM memy_values WHERE key LIKE 'purge_work/%/evidence/%')",
		},
		"extra_proof":       {"two_sources_forget", nil, proof},
		"epoch_order":       {"revise_after_epoch", epochs, ""},
		"creation_changed":  {"revise_after_epoch", stageEdit(1, "created_at", "2024-06-01T00:00:00Z"), ""},
		"related_forgotten": {"append_after_forget", relatedTo("b"), ""},
		"related_closed":    {"supersede_then_forget", relatedTo("c"), ""},
		"related_backwards": {"related_order", relatedTo("c"), ""},
		"plain_lineage": {
			"duplicate",
			recordEdit("b", func(d object) { nested(d, "reconciliation")["mode"] = "append" }),
			"",
		},
		"two_modes": {"supersede_two_forget", recordEdit("b", func(d object) {
			d["state"] = stateConflicted
			change, _ := items(d, "transitions")[0].(object)
			change["state"] = stateConflicted
		}), ""},
		"policy_record":   {"one_record", recordEdit("a", func(d object) { d["authority_policy_version"] = "v2" }), ""},
		"policy_approval": {"one_record", nil, fmt.Sprintf(set, "policy_version", "v2", "acceptance/%")},
		"survived_source": {
			"forget_other_source",
			nil,
			"UPDATE memy_values SET key=replace(key,'" + hash("t") + "','" + hash("x") + "') WHERE key LIKE 'edge/%'",
		},
		"survived_input": {
			"forget_one_by_one",
			nil,
			"INSERT INTO memy_values(scope,key,version,value) SELECT scope,column1,2,NULL FROM memy_generations,(VALUES('edge/lineage/" +
				hash(
					"a",
				) + "/" + hash(
				"b",
			) + "/00000000000000000001'),('edge/record/" + hash(
				"b",
			) + "/lineage/" + hash(
				"a",
			) + "/00000000000000000001'))",
		},
		"swept_early": {"sweep_before_record", nil, erase},
		"unselected_marker": {
			"forget_unknown_record",
			nil,
			erase + "; INSERT INTO memy_values(scope,key,version,value) SELECT j.scope,'purge_work/'||substr(j.key,11)||'/origins/'||substr(p.key,10),2,NULL FROM memy_values j,memy_values p WHERE j.key LIKE 'purge_job/%' AND p.key LIKE 'proposal/%' AND p.value IS NULL",
		},
		"extract_epochs":  {"extract_after_epoch", oneOf(kindEpoch, json.Number("0")), ""},
		"extract_sources": {"extract_after_epoch", oneOf("extractor", "other"), ""},
		"sweep_low_cas":   {"sweep_five", nil, "UPDATE memy_values SET version=11 WHERE key LIKE 'sweep_job/%'"},
		"sweep_expired_cas": {
			"sweep_committed_proposal",
			nil,
			"UPDATE memy_values SET version=2 WHERE key LIKE 'sweep_job/%'",
		},
		"sweep_no_position": {"sweep_five", nil, fmt.Sprintf(set, "after", "", "sweep_job/%")},
		"sweep_first_position": {
			"sweep_five",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',(SELECT min(key) FROM memy_values WHERE key LIKE 'proposal_revision/%')) AS BLOB) WHERE key LIKE 'sweep_job/%'",
		},
		"large_chunk": {
			"forget_two_chunks",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.batch.records',json_array(json_extract(value,'$.data.batch.records[#-1]'))) AS BLOB) WHERE key LIKE 'purge/%'",
		},
		"cleanup_low_cas": {
			"forget_two_chunks",
			nil,
			"UPDATE memy_values SET version=12 WHERE key LIKE 'purge/%' OR key LIKE 'purge_job/%'",
		},
		"cleanup_part": {"released", nil, fmt.Sprintf(set, "part", "finish", "purge_job/%")},
		"queue_order": {
			"forget_scope",
			nil,
			swap + "UPDATE memy_values SET value=CAST(json_set(value,'$.data.batch.records',json((SELECT json_group_array(id) FROM (SELECT json_extract(value,'$.data.id') AS id FROM memy_values WHERE key LIKE 'purge_work/%/queue/%' ORDER BY key)))) AS BLOB) WHERE key LIKE 'purge/%'",
		},
	}
}

// impossibleOrders are histories that a closed scope or the creation order of
// proposals rules out.
func impossibleOrders() map[string]contradiction {
	const zero = "0000000000000000000000000000000000000000000000000000000000000000"
	input := []any{object{"record_id": "x", "revision": json.Number("1")}}
	edge := hash("a") + "/" + hash("b") + "/00000000000000000001"
	back := hash("b") + "/lineage/" + hash("a") + "/00000000000000000001"
	return map[string]contradiction{
		"sweep_remember": {"sweep_own", payloadEdit("p", kindEpoch, json.Number("1")), ""},
		"sweep_commit": {
			"sweep_own",
			payloadEdit("c", kindEpoch, json.Number("1")),
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.recorded_at','2025-01-01T01:30:00Z') AS BLOB) WHERE key='" + key(
				"head",
				"c",
			) +
				"' OR key LIKE '" + key(
				kindRecord,
				"c",
			) + "/%'; " +
				"UPDATE memy_values SET value=CAST(json_set(value,'$.data.recorded_at',(SELECT json_extract(value,'$.data.revoked_at') FROM memy_values WHERE key LIKE 'purge/%')) AS BLOB) WHERE key='epoch'",
		},
		"sweep_reintroduce": {"sweep_own_readmit", func(_ string, d object) {
			if text(d, "action") == "reintroduce" {
				d[kindEpoch] = json.Number("3")
			}
		}, ""},
		"sweep_reason": {"sweep_own", func(_ string, d object) {
			if d["reason_digest"] != nil {
				d["reason_digest"] = zero
			}
		}, ""},
		"sweep_later_position": {
			"sweep_then_records",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',(SELECT max(key) FROM memy_values WHERE key LIKE 'proposal_revision/%')) AS BLOB) WHERE key LIKE 'sweep_job/%'",
		},
		"sweep_later_cas": {
			"sweep_then_records",
			nil,
			"UPDATE memy_values SET version=5 WHERE key LIKE 'sweep_job/%'",
		},
		"sweep_scan_order": {
			"sweep_own_two",
			nil,
			"CREATE TEMP TABLE w AS SELECT json_extract(value,'$.data.batch.selector.id') AS id,json_extract(value,'$.data.batch.epoch') AS epoch,json_extract(value,'$.data.revoked_at') AS at FROM memy_values WHERE key LIKE 'purge/%'; " +
				"UPDATE memy_values SET value=CAST(json_set(value,'$.data.batch.epoch',(SELECT epoch FROM w WHERE id<>json_extract(value,'$.data.batch.selector.id')),'$.data.revoked_at',(SELECT at FROM w WHERE id<>json_extract(value,'$.data.batch.selector.id'))) AS BLOB) WHERE key LIKE 'purge/%'; " +
				"UPDATE memy_values SET value=CAST(json_set(value,'$.data.epoch',(SELECT epoch FROM w WHERE id<>json_extract(value,'$.data.selector.id'))) AS BLOB) WHERE key LIKE 'revocation/%'; " +
				"UPDATE memy_values SET value=CAST(json_set(value,'$.data.recorded_at',(SELECT at FROM w WHERE id<>json_extract(value,'$.data.id'))) AS BLOB) WHERE key LIKE 'head/%' AND json_extract(value,'$.data.state')='revoked'",
		},
		"own_result": {"revise_cycle", func(k string, d object) {
			if strings.HasPrefix(k, "proposal") && number(d, "revision") == 1 {
				d["lineage"] = input
			}
		}, ""},
		"extract_own_result": {"extract_cycle", payloadEdit("b", "lineage", input), ""},
		"extract_limit": {
			"extract_many",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.proposals',json((SELECT json_group_array(json(e.value)) FROM memy_values o,json_each(CAST(o.value AS TEXT),'$.data.proposals') e WHERE o.key LIKE 'operation/%'))) AS BLOB) WHERE key=(SELECT min(key) FROM memy_values WHERE key LIKE 'operation/%'); " +
				"DELETE FROM memy_values WHERE key=(SELECT max(key) FROM memy_values WHERE key LIKE 'operation/%')",
		},
		"seen_before_input": {
			"seen_input",
			nil,
			"INSERT INTO memy_values(scope,key,version,value) SELECT scope,column1,2,NULL FROM memy_generations,(VALUES('edge/lineage/" + edge + "'),('edge/record/" + back + "'))",
		},
		"known_root": {
			"source_and_lineage",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.root','" + zero + "') AS BLOB) WHERE key LIKE 'purge_work/%/evidence/%' AND json_extract(value,'$.data.ref.record_id')='b'",
		},
		"unseen_change": {
			"unseen_decision",
			nil,
			"UPDATE memy_values SET version=version+1 WHERE key='" + key(
				"head",
				"a",
			) + "' OR key LIKE '" + key(
				kindRecord,
				"a",
			) + "/%'",
		},
	}
}

// impossibleRemains contradict what survivors still say about erased content.
func impossibleRemains() map[string]contradiction {
	const swept = "UPDATE memy_values SET version=version+3,value=CAST(json_set(value,'$.data.after',(SELECT 'proposal_revision/'||substr(key,-64)||'/00000000000000000001' FROM memy_values WHERE key LIKE 'purge_work/%/origins/%')) AS BLOB) WHERE key LIKE 'sweep_job/%'; " +
		"DELETE FROM memy_values WHERE key LIKE 'purge_work/%/origins/%'"
	const moved = "UPDATE memy_values SET key='purge_work/'||(SELECT substr(o.key,7) FROM memy_values o WHERE o.key LIKE 'purge/%' AND substr(o.key,7)<>substr(memy_values.key,12,64))||substr(key,76) WHERE key LIKE 'purge_work/%/origins/%'"
	const position = "UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',%s) AS BLOB) WHERE key LIKE 'sweep_job/%%'"
	depends := func(id, input string) string {
		return "INSERT INTO memy_values(scope,key,version,value) SELECT scope,column1,2,NULL FROM memy_generations,(VALUES('edge/lineage/" +
			hash(
				input,
			) + "/" + hash(
			id,
		) + "/00000000000000000001'),('edge/record/" + hash(
			id,
		) + "/lineage/" + hash(
			input,
		) + "/00000000000000000001'))"
	}
	decided := func(k, at string) func(string, object) {
		return func(name string, d object) {
			if !strings.HasPrefix(name, k) {
				return
			}
			for _, v := range items(d, "transitions") {
				change, _ := v.(object)
				change["at"] = at
			}
		}
	}
	return map[string]contradiction{
		"swept_after_scope":     {"swept_after_scope", nil, swept},
		"marked_after_scope":    {"forget_after_scope", nil, moved},
		"marked_before_sibling": {"extract_then_forget", nil, moved},
		"swept_before_sibling":  {"extract_after_sweep", nil, swept},
		"replaced_input":        {"superseded_input", nil, depends("a", "b")},
		"inactive_input":        {"conflicted_input", nil, depends("a", "b")},
		"inactive_erased_input": {"conflicted_erased", nil, depends("d", "a")},
		"foreign_source": {
			"shared_erased",
			nil,
			"UPDATE memy_values SET key=replace(key,'" + hash("s") + "','" + hash("other") +
				"') WHERE key LIKE 'edge/%' AND key LIKE '%" + hash("y") + "%'",
		},
		"decision_in_sweep":    {"sweep_own_conflict", decided("", "2025-01-01T02:10:03Z"), ""},
		"sweep_known_position": {"sweep_shared", nil, fmt.Sprintf(position, "''")},
		"sweep_known_cas":      {"sweep_shared", nil, "UPDATE memy_values SET version=3 WHERE key LIKE 'sweep_job/%'"},
		"change_after_end": {
			"erased_after_erased",
			nil,
			"UPDATE memy_values SET version=version+1 WHERE key='" + key("head", "a") +
				"' OR key LIKE '" + key(kindRecord, "a") + "/%'",
		},
		"sweep_later_revision_position": {
			"sweep_then_revise",
			nil,
			fmt.Sprintf(
				position,
				"(SELECT max(key) FROM memy_values WHERE key LIKE 'proposal_revision/%2')",
			) + "; UPDATE memy_values SET version=3 WHERE key LIKE 'sweep_job/%'",
		},
		"sweep_unread_position": {
			"sweep_then_forget",
			nil,
			"UPDATE memy_values SET version=2 WHERE key LIKE 'sweep_job/%'",
		},
		"revise_replaced_input": {"commit_before_revise",
			payloadEdit("q", "lineage", []any{object{"record_id": "b", "revision": json.Number("1")}}), ""},
		"late_decision": {"conflict_then_append", decided(key(kindRecord, "z")+"/", "2025-01-01T00:01:30Z"), ""},
		"sweep_unowned_cas": {
			"sweep_twice_expired",
			nil,
			"UPDATE memy_values SET version=1000 WHERE key=(SELECT key FROM memy_values WHERE key LIKE 'sweep_job/%' ORDER BY version LIMIT 1)",
		},
	}
}

// impossibleCommits break the order of one Commit, or count steps for content
// that was stored later.
func impossibleCommits() map[string]contradiction {
	// x changes a, although it also depends on it.
	replaced := func(mode, state string) contradiction {
		return contradiction{"", recordEdit("x", func(d object) {
			nested(d, "reconciliation")["mode"] = mode
			if mode == modeConflict {
				d["state"], d["initial_state"] = state, state
			}
		}), "UPDATE memy_values SET version=version+1,value=CAST(json_set(value,'$.data.state','" + state +
			"','$.data.transitions',json_array(json_object('at',(SELECT json_extract(value,'$.data.recorded_at') FROM memy_values WHERE key='" + key("head", "x") +
			"'),'state','" + state + "','decision',json_object('record_id','x','revision',1)))) AS BLOB) WHERE key='" + key("head", "a") +
			"' OR key LIKE '" + key(kindRecord, "a") + "/%'"}
	}
	from := func(history string, c contradiction) contradiction {
		c.history = history
		return c
	}
	first, second := key(kindRecord, "a")+"/"+paddedRevision(1), key(kindRecord, "a")+"/"+paddedRevision(2)
	link := "('edge/lineage/" + hash(
		"z",
	) + "/" + hash(
		"a",
	) + "/" + paddedRevision(
		1,
	) + "'),('edge/record/" + hash(
		"a",
	) + "/lineage/" + hash(
		"z",
	) + "/" + paddedRevision(
		1,
	) + "')"
	return map[string]contradiction{
		"superseded_own_input":  from("compared_input", replaced(modeSupersede, stateSuperseded)),
		"conflicted_own_input":  from("compared_input", replaced(modeConflict, stateConflicted)),
		"superseded_own_source": from("compared_source", replaced(modeSupersede, stateSuperseded)),
		"erased_own_input": {
			"supersede_forget",
			nil,
			"INSERT INTO memy_values(scope,key,version,value) SELECT scope,column1,2,NULL FROM memy_generations,(VALUES" + link + ")",
		},
		"cleanup_later_rows": {
			"forget_then_many",
			nil,
			"UPDATE memy_values SET version=version+150 WHERE key LIKE 'purge/%' OR key LIKE 'purge_job/%'",
		},
		"sweep_later_record": {
			"sweep_then_conflict",
			nil,
			"UPDATE memy_values SET version=version+3 WHERE key LIKE 'sweep_job/%'",
		},
		"sweep_kept_position": {
			"sweep_kept_revision",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',substr(json_extract(value,'$.data.after'),1,length(json_extract(value,'$.data.after'))-1)||'1') AS BLOB) WHERE key LIKE 'sweep_job/%'",
		},
		"sweep_kept_cas": {
			"sweep_kept_twice",
			nil,
			"UPDATE memy_values SET version=3,value=CAST(json_set(value,'$.data.after','') AS BLOB) WHERE key=(SELECT min(key) FROM memy_values WHERE key LIKE 'sweep_job/%')",
		},
		"last_revision_changed": {
			"own_supersede_forget",
			nil,
			"UPDATE memy_values SET version=5-version WHERE key IN ('" + first + "','" + second + "')",
		},
		"replaced_revision": {
			"revised_conflict",
			nil,
			"UPDATE memy_values SET key=replace(key,'" + hash(
				"t",
			) + "','" + hash(
				"s",
			) + "') WHERE key LIKE 'edge/%' AND key LIKE '%" + hash(
				"y",
			) + "%'",
		},
		"previous_epoch_revision": {
			"revised_after_epoch",
			nil,
			"UPDATE memy_values SET version=version-2 WHERE key=(SELECT 'proposal/'||substr(key,-64) FROM memy_values WHERE key LIKE 'purge_work/%/origins/%'); " +
				"UPDATE memy_values SET version=version-1 WHERE key=(SELECT 'acceptance/'||substr(key,-64) FROM memy_values WHERE key LIKE 'purge_work/%/origins/%'); " +
				"DELETE FROM memy_values WHERE key=(SELECT 'proposal_revision/'||substr(key,-64)||'/" + paddedRevision(
				2,
			) + "' FROM memy_values WHERE key LIKE 'purge_work/%/origins/%') OR (key LIKE 'operation/%' AND json_extract(value,'$.data.action')='revise')",
		},
	}
}

// impossibleCounts have versions that no order of the same writes produces.
func impossibleCounts() map[string]contradiction {
	sweep := func(history string, n int) contradiction {
		return contradiction{
			history,
			nil,
			fmt.Sprintf("UPDATE memy_values SET version=version+%d WHERE key LIKE 'sweep_job/%%'", n),
		}
	}
	changed := func(history string) contradiction {
		return contradiction{history, nil, "UPDATE memy_values SET version=version+1 WHERE key='" + key("head", "a") +
			"' OR key LIKE '" + key(kindRecord, "a") + "/%'"}
	}
	return map[string]contradiction{
		"cleanup_one_step": {
			"slowest_cleanup",
			nil,
			"UPDATE memy_values SET version=version+1 WHERE key LIKE 'purge/%' OR key LIKE 'purge_job/%'",
		},
		"sweep_read_one_more":   sweep("sweep_read_then_forget", 1),
		"sweep_read_erased":     sweep("sweep_read_then_forget", 2),
		"sweep_erased_before":   sweep("forget_then_sweep", 1),
		"sweep_first_position":  sweep("sweep_first_expired", 1),
		"sweep_both_position":   sweep("sweep_both_expired", 1),
		"sweep_second_position": sweep("sweep_second_expired", -1),
		"sweep_erased_twice": {
			"sweep_expired_twice",
			nil,
			"UPDATE memy_values SET version=5 WHERE key LIKE 'sweep_job/%'",
		},
		"cleanup_erased_rows": {
			"cleanup_after_cleanup",
			nil,
			"UPDATE memy_values SET version=version+8 WHERE substr(key,instr(key,'/')+1) IN " +
				"(SELECT substr(key,7) FROM memy_values WHERE key LIKE 'purge/%' AND json_extract(value,'$.data.batch.selector.kind')='source') AND key LIKE 'purge%'",
		},
		"superseded_by_two":      changed("superseded_by_erased"),
		"changed_after_closing":  changed("superseded_then_conflict"),
		"changed_own_dependency": changed("dependent_forget"),
		"sweep_without_room": {
			"sweep_between_commits",
			nil,
			"UPDATE memy_values SET value=CAST(replace(CAST(value AS TEXT),'.000000002Z','.000000001Z') AS BLOB) " +
				"WHERE key='epoch' OR key='" + key("head", "b") + "' OR key LIKE '" + key(kindRecord, "b") + "/%'",
		},
	}
}

// payloadEdit changes a field in every copy of the proposal with this payload.
// impossibleTogether fit every single row, but no order of writes explains them all.
func impossibleTogether() map[string]contradiction {
	sweep := func(history string, n int) contradiction {
		return contradiction{
			history,
			nil,
			fmt.Sprintf("UPDATE memy_values SET version=version+%d WHERE key LIKE 'sweep_job/%%'", n),
		}
	}
	changed := func(history, id string) contradiction {
		return contradiction{history, nil, "UPDATE memy_values SET version=version+1 WHERE key='" + key("head", id) +
			"' OR key='" + key(kindRecord, id) + "/" + paddedRevision(1) + "'"}
	}
	// read makes the only Sweep end after one of the proposals.
	read := func(history string, n int, last string) contradiction {
		return contradiction{history, nil, fmt.Sprintf(
			"UPDATE memy_values SET version=version+%d,value=CAST(json_set(value,'$.data.after',(SELECT %s(key) "+
				"FROM memy_values WHERE key LIKE 'proposal_revision/%%')) AS BLOB) WHERE key LIKE 'sweep_job/%%'", n, last,
		)}
	}
	approved := func(n int) contradiction {
		return contradiction{"two_policies_one_revision", nil, fmt.Sprintf(
			"UPDATE memy_values SET version=version-%d WHERE key LIKE 'acceptance/%%' AND value IS NULL", n,
		)}
	}
	// mark makes a Forget claim a proposal.
	mark := func(epoch int, which string) string {
		return fmt.Sprintf("INSERT INTO memy_values(scope,key,version,value) "+
			"SELECT f.scope,'purge_work/'||substr(f.key,7)||'/origins/'||substr(p.key,19,64),2,NULL "+
			"FROM memy_values f,memy_values p WHERE f.key LIKE 'purge/%%' AND "+
			"json_extract(f.value,'$.data.batch.epoch')=%d AND p.key LIKE 'proposal_revision/%%' AND %sEXISTS "+
			"(SELECT 1 FROM memy_values o WHERE o.key LIKE 'purge_work/%%/origins/'||substr(p.key,19,64))", epoch, which)
	}
	// counted gives one row of a selector a write of another.
	counted := func(history, kind, id string) contradiction {
		return contradiction{
			history,
			nil,
			fmt.Sprintf(
				"UPDATE memy_values SET version=version-1 WHERE key='%s'; UPDATE memy_values SET version=version+1 WHERE key='%s'",
				key(kindRevocation, kind+"/"+id),
				key(kindRevocation, "source/t"),
			),
		}
	}
	return map[string]contradiction{
		"dependent_not_read":           sweep("dependent_before_expired", -1),
		"dependent_not_read_of_three":  sweep("dependents_before_expired", -1),
		"dependents_not_read":          sweep("dependents_before_expired", -3),
		"many_dependents_not_read":     sweep("many_dependents_before_expired", -1),
		"sweep_after_finished_forget":  sweep("proposal_between_forget_and_sweep", 1),
		"lifted_another_source":        counted("one_of_two_lifted", kindSource, "s"),
		"lifted_source_not_scope":      counted("scope_lifted_not_source", kindScope, ""),
		"kept_without_lift":            counted("kept_after_lift", kindSource, "s"),
		"extracted_before_replacement": {"extract_before_replacement", nil, extractedInstead},
		"extracted_after_replacement":  {"extract_after_replacement", nil, extractedInstead},
		"extracted_before_shared_input": {"extract_two_conflicts", func(k string, d object) {
			if strings.HasPrefix(k, key("record", "y")) || k == key("head", "y") {
				for _, v := range items(d, "transitions") {
					v.(object)["at"] = "2025-01-01T00:30:00Z"
				}
			}
		}, ""},
		"extracted_after_closed_input": {"extract_kept_and_erased", func(k string, d object) {
			switch {
			case strings.HasPrefix(k, key("record", "n")) || k == key("head", "n"):
				d[fieldRecordedAt] = "2025-01-01T00:00:30Z"
			case strings.HasPrefix(k, key("record", "i")) || k == key("head", "i"):
				for _, v := range items(d, "transitions") {
					v.(object)["at"] = "2025-01-01T00:00:30Z"
				}
			}
		}, ""},
		"commit_without_time": {
			"no_time_for_commit",
			nil,
			"UPDATE memy_values SET value=CAST(replace(CAST(value AS TEXT),'.000000002Z','.000000001Z') AS BLOB) " +
				"WHERE value IS NOT NULL",
		},
		"proposal_nobody_erased": {
			"two_sweeps_two_proposals",
			nil,
			"UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',(SELECT substr(key,1,length(key)-1)||'1' " +
				"FROM memy_values WHERE key LIKE 'proposal_revision/%2')) AS BLOB) WHERE key LIKE 'sweep_job/%'",
		},
		"one_change_two_revisions": changed("one_decider_two_revisions", "a"),
		"changed_by_later_one":     changed("decided_after_closing", "a"),
		"changed_by_deep_input":    changed("input_of_an_input", "a"),
		"sweep_read_later_epoch":   sweep("sweep_before_everything", 1),
		"cleanup_read_later_epoch": {
			"cleanup_before_everything",
			nil,
			"UPDATE memy_values SET version=version+1 WHERE substr(key,instr(key,'/')+1) IN " +
				"(SELECT substr(key,7) FROM memy_values WHERE key LIKE 'purge/%' AND json_extract(value,'$.data.batch.epoch')=1) AND key LIKE 'purge%'",
		},
		"input_after_conflict":       changed("conflict_then_input", "c"),
		"changed_by_closed_input":    changed("closed_deep_input", "a"),
		"changed_by_duplicate":       changed("duplicate_of_kept", "a"),
		"one_approval_two_policies":  approved(1),
		"no_approval_two_policies":   approved(2),
		"sweep_read_withdrawn":       read("withdrawn_then_lifted", 2, "max"),
		"sweep_read_withdrawn_scope": read("scope_then_lifted", 2, "max"),
		"sweep_read_first_extracted": read("pair_after_sweep", 1, "min"),
		"sweep_read_last_extracted":  read("pair_after_sweep", 1, "max"),
		"extracted_before_input": {"extract_after_input", func(k string, d object) {
			if strings.HasPrefix(k, "record/") || strings.HasPrefix(k, "head/") {
				for _, v := range items(d, "transitions") {
					v.(object)["at"] = "2025-01-01T00:00:30Z"
				}
			}
		}, ""},
		"marked_by_another_source": {"forget_of_another_source", nil, mark(1, "")},
		"marked_by_second_forget": {
			"extract_two_forgets",
			nil,
			"UPDATE memy_values SET key='purge_work/'||(SELECT substr(key,7) FROM memy_values WHERE key LIKE 'purge/%' AND " +
				"json_extract(value,'$.data.batch.epoch')=2)||substr(key,76) WHERE key LIKE 'purge_work/%/origins/%'",
		},
		"marked_before_record": {
			"proposal_before_record",
			nil,
			mark(
				2,
				"NOT ",
			) + "; UPDATE memy_values SET version=2,value=CAST(json_set(value,'$.data.after','') AS BLOB) " +
				"WHERE key=(SELECT key FROM memy_values WHERE key LIKE 'sweep_job/%' ORDER BY version DESC LIMIT 1)",
		},
		"one_proposal_two_inputs": {"two_proposals_two_inputs", nil, withoutProposal},
		"sweep_read_half_a_pair":  sweep("sweep_read_pair", -1),
		"sweep_missed_input":      sweep("sweep_read_input", -1),
		"sweep_missed_input_pair": sweep("sweep_read_input", -2),
		"sweep_missed_more":       sweep("sweep_read_input", -3),
	}
}

// relink gives an erased revision another input.
func relink(id string, revision uint64, old, input string) string {
	return fmt.Sprintf("UPDATE memy_values SET key=replace(key,'%[2]s','%[3]s') "+
		"WHERE key IN ('edge/record/%[1]s/lineage/%[2]s/%[4]s','edge/lineage/%[2]s/%[1]s/%[4]s')",
		hash(id), hash(old), hash(input), paddedRevision(revision))
}

// impossibleKept lists edits of rows that survive.
func impossibleKept() map[string]contradiction {
	// owned gives the cleanup that a Sweep started more calls than the Sweep made.
	owned := func(history string, n int) contradiction {
		return contradiction{history, nil, fmt.Sprintf(
			"UPDATE memy_values SET version=version+%d WHERE key LIKE 'purge/%%' OR key LIKE 'purge_job/%%'", n,
		)}
	}
	later := func(_ string, d object) {
		for _, payload := range []string{"P", "Q"} {
			payloadEdit(payload, kindEpoch, json.Number("2"))("", d)
		}
	}
	replacedInput := payloadEdit("P2", fieldLineage, []any{object{"record_id": "i", "revision": json.Number("1")}})
	return map[string]contradiction{
		"revised_before_extract":         {"extract_then_revise", replacedInput, ""},
		"revised_before_extract_dispute": {"extract_then_revise_dispute", replacedInput, ""},
		"revised_before_extract_kept":    {"extract_then_revise_kept", replacedInput, ""},
		"approval_missing_of_many": {
			"many_approvals", nil,
			"UPDATE memy_values SET version=version-1 WHERE key LIKE 'acceptance/%' AND value IS NULL",
		},
		"input_between_ends_of_many": {
			"input_between_ends_of_many", nil,
			fmt.Sprintf("UPDATE memy_values SET key=replace(key,'%[2]s','%[3]s') "+
				"WHERE key LIKE 'edge/record/%[1]s/lineage/%[2]s/%%' OR key LIKE 'edge/lineage/%[2]s/%[1]s/%%'",
				hash("p"), hash("k"), hash("a")),
		},
		"chained":          {"chained", nil, relink("a", 1, "k", "x")},
		"chained_of_many":  {"chained_of_many", nil, relink("a", 1, "k", "x")},
		"replaced":         {"replaced", nil, relink("c", 3, "k", "d")},
		"replaced_of_many": {"replaced_of_many", nil, relink("c", 3, "k", "d")},
		"parallel":         {"parallel", nil, relink("c", 3, "k", "d") + ";" + relink("d", 3, "l", "c")},
		"parallel_of_many": {"parallel_of_many", nil, relink("c", 3, "k", "d") + ";" + relink("d", 3, "l", "c")},
		"parallel_shared":  {"parallel_shared", nil, relink("c", 3, "k", "d") + ";" + relink("d", 3, "l", "c")},
		"deep":             {"deep", nil, relink("c2", 1, "j", "y")},
		"deep_of_many":     {"deep_of_many", nil, relink("c2", 1, "j", "y")},
		"decided_after_input_of_many": {
			"decided_after_input_of_many", nil,
			fmt.Sprintf("UPDATE memy_values SET version=version+1 WHERE key='record/%[1]s/%[2]s' OR key='head/%[1]s'",
				hash("r"), paddedRevision(1)),
		},
		"inputs_apart_of_many": {
			"inputs_apart_of_many", nil,
			fmt.Sprintf("UPDATE memy_values SET key=replace(key,'%[2]s','%[3]s') "+
				"WHERE key LIKE 'edge/record/%[1]s/lineage/%[2]s/%%' OR key LIKE 'edge/lineage/%[2]s/%[1]s/%%'",
				hash("z"), hash("d"), hash("c")),
		},
		"cleanup_without_sweep":       owned("dependent_before_expired", 1),
		"cleanup_without_sweep_many":  owned("dependent_before_expired", 5),
		"stored_after_replaced_input": {"input_replaced_before_lift", later, ""},
		"extracted_after_dispute":     {"extract_input_disputed_before_lift", later, ""},
		"extracted_without_common_time": {"extract_of_two_kept", func(k string, d object) {
			switch {
			case strings.HasPrefix(k, key("record", "k")) || k == key("head", "k"):
				d[fieldRecordedAt] = "2025-01-01T00:00:58Z"
			case strings.HasPrefix(k, key("record", "j")) || k == key("head", "j"):
				d[fieldRecordedAt] = "2025-01-01T00:00:50Z"
			case strings.HasPrefix(k, key("record", "i")) || k == key("head", "i"):
				for _, v := range items(d, "transitions") {
					v.(object)["at"] = "2025-01-01T00:00:50Z"
				}
			}
		}, ""},
	}
}

func payloadEdit(payload, field string, value any) func(string, object) {
	want := base64.StdEncoding.EncodeToString([]byte(strconv.Quote(payload)))
	return func(_ string, d object) {
		for _, p := range []object{d, nested(d, kindProposal)} {
			if p == nil || text(p, "payload") != want {
				continue
			}
			p[field] = value
		}
	}
}

func recordEdit(id string, edit func(object)) func(string, object) {
	return func(k string, d object) {
		if k == key("head", id) || strings.HasPrefix(k, key(kindRecord, id)+"/") {
			edit(d)
		}
	}
}

func relatedTo(id string) func(string, object) {
	return recordEdit(id, func(d object) {
		nested(d, "reconciliation")["related"] = []any{object{"record_id": "a", "revision": json.Number("1")}}
	})
}

// oneOf changes a field of one proposal in all of its documents.
func oneOf(field string, value any) func(string, object) {
	chosen := ""
	return func(k string, d object) {
		if !strings.HasPrefix(k, "proposal") {
			return
		}
		if chosen == "" {
			chosen = text(d, "id")
		}
		if text(d, "id") == chosen {
			d[field] = value
		}
	}
}

// rewritten edits documents and seals every proposal and approval again.
func rewritten(t *testing.T, src string, edit func(string, object)) string {
	t.Helper()
	if edit == nil {
		return ""
	}
	db, err := connect(src, "mode=ro&immutable=1")
	requireOK(t, err)
	defer func() { requireOK(t, db.Close()) }()
	rows, err := db.QueryContext(t.Context(), "SELECT key,value FROM memy_values WHERE value IS NOT NULL")
	requireOK(t, err)
	defer func() { requireOK(t, rows.Close()) }()
	docs, digests := map[string]object{}, map[string]string{}
	for rows.Next() {
		var k string
		var raw []byte
		requireOK(t, rows.Scan(&k, &raw))
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var doc object
		requireOK(t, dec.Decode(&doc))
		docs[k] = doc
	}
	requireOK(t, rows.Err())
	for k, doc := range docs {
		d := nested(doc, "data")
		edit(k, d)
		p := d
		if text(doc, "kind") == kindRecord {
			p = nested(d, kindProposal)
		}
		if old := text(p, "digest"); text(p, "payload_codec") != "" {
			p["digest"] = proposalDigest(p)
			digests[old] = text(p, "digest")
		}
	}
	var query strings.Builder
	for k, doc := range docs {
		if text(doc, "kind") == kindAcceptance {
			d := nested(doc, "data")
			d["digest"] = digests[text(d, "digest")]
		}
		raw, encodeErr := json.Marshal(doc)
		requireOK(t, encodeErr)
		fmt.Fprintf(&query, "UPDATE memy_values SET value=x'%x' WHERE key='%s'; ", raw, k)
	}
	return query.String()
}

// retarget moves a completed withdrawal to another selector consistently.
func retarget(kind, id, nextKind, nextID string) string {
	const set = "UPDATE memy_values SET value=CAST(json_set(value,'$.data.%[1]sselector.kind','%[2]s','$.data.%[1]sselector.id','%[3]s') AS BLOB) WHERE key LIKE '%[4]s' AND json_extract(value,'$.data.%[1]sselector.kind')='%[5]s'; "
	old, next := key("revocation", kind+"/"+id), key("revocation", nextKind+"/"+nextID)
	return fmt.Sprintf(set, "batch.", nextKind, nextID, "purge/%", kind) +
		fmt.Sprintf(set, "", nextKind, nextID, old, kind) +
		fmt.Sprintf("UPDATE memy_values SET key='%s' WHERE key='%s'", next, old)
}

func historyApproval(t *testing.T, src string) approval {
	t.Helper()
	sum, err := checksum(src)
	requireOK(t, err)
	return approval{
		Owner:    "fixture",
		Snapshot: sum,
		Scopes:   []memy.Scope{{Tenant: "t", Namespace: "n", Subject: "p"}},
		Reviewed: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Stopped:  true,
		Resolved: true,
		Current:  true,
		Approved: true,
	}
}

func TestIntegrationTransfer(t *testing.T) {
	// Arrange
	src, old, a := oldFixture(t)
	dir := filepath.Dir(src)
	dst := filepath.Join(dir, "v4.db")
	ctx := t.Context()
	before, err := migrate(ctx, src, "", a, nil)
	requireOK(t, err)
	restore := filepath.Join(dir, "rollback.db")
	backup, err := os.ReadFile(src)
	requireOK(t, err)
	requireOK(t, os.WriteFile(restore, backup, 0600))
	runOld(t, dir, old, "rollback", restore)
	checkRefusals(t, src, a, before[0].Rows)
	checkCrash(t, src, a, before[0].Rows)
	checkRelations(t, src, a)

	// Act
	got, err := migrate(ctx, src, dst, a, nil)
	requireOK(t, err)
	runOld(t, dir, old, "reject", dst)
	again, err := migrate(ctx, src, filepath.Join(dir, "repeat.db"), a, nil)
	requireOK(t, err)

	// Assert
	if !reflect.DeepEqual(before, got) || !reflect.DeepEqual(got, again) {
		t.Fatal("non-repeatable reconciliation")
	}
	sum, err := checksum(src)
	requireOK(t, err)
	if sum != a.Snapshot {
		t.Fatal("changed source")
	}
	for _, r := range got {
		if len(r.Receipts) != 4 || len(r.Dropped) != 5 {
			t.Fatal("unexpected inventory")
		}
	}
	checkInventory(t, src, dst, a)
	raw, err := json.Marshal(got)
	requireOK(t, err)
	requireOK(t, os.WriteFile(filepath.Join(dir, "reconciliation"), raw, 0600))
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIntegrationTransferredProcess$")
	cmd.Env = append(os.Environ(), "MEMY_TRANSFER_TEST_DIR="+dir)
	if raw, childErr := cmd.CombinedOutput(); childErr != nil {
		t.Fatalf("child: %s %v", raw, childErr)
	}
}

func checkRefusals(t *testing.T, src string, a approval, half int) {
	t.Helper()
	dir := filepath.Dir(src)
	dst := filepath.Join(dir, "partial.db")
	ctx := t.Context()
	unresolved := a
	unresolved.Resolved = false
	_, err := migrate(ctx, src, dst, unresolved, nil)
	if !errors.Is(err, memy.ErrInvalid) {
		t.Fatalf("unresolved=%v", err)
	}
	_, err = migrate(ctx, src, dst, a, func(n int) error {
		if n == half {
			return context.Canceled
		}
		return nil
	})
	if _, statErr := os.Stat(dst); !errors.Is(statErr, os.ErrNotExist) || !errors.Is(err, context.Canceled) {
		t.Fatalf("partial=%v stat=%v", err, statErr)
	}
	requireOK(t, os.WriteFile(dst, []byte("owned"), 0600))
	_, err = migrate(ctx, src, dst, a, nil)
	data, readErr := os.ReadFile(dst)
	if !errors.Is(err, memy.ErrConflict) || readErr != nil || string(data) != "owned" {
		t.Fatalf("existing=%v read=%v", err, readErr)
	}
	for name, query := range map[string]string{
		"v1":               "UPDATE memy_schema SET version=1",
		"future":           "UPDATE memy_schema SET version=5",
		"unknown":          "ALTER TABLE memy_values ADD COLUMN unsupported INTEGER",
		"missing_epoch":    "UPDATE memy_values SET value=NULL WHERE key='epoch'",
		"missing_forget":   "UPDATE memy_values SET value=NULL WHERE key LIKE 'operation/%' AND json_extract(value,'$.data.action')='forget'",
		"missing_ledger":   "UPDATE memy_values SET value=NULL WHERE key LIKE 'revocation/%'",
		"missing_evidence": "UPDATE memy_values SET value=NULL WHERE key LIKE 'purge_work/%/evidence/%'",
		"wrong_receipt":    "UPDATE memy_values SET value=CAST(json_set(value,'$.data.receipt.canonical_committed',json('false')) AS BLOB) WHERE json_extract(value,'$.data.action')='commit'",
		"invalid_number":   "UPDATE memy_values SET value=CAST(json_set(value,'$.data.value',1.0) AS BLOB) WHERE key='epoch'",
		"unsupported":      "UPDATE memy_schema SET version=2",
		"codec":            `UPDATE memy_values SET value=CAST(json_set(value,'$.data.payload_codec','unknown') AS BLOB) WHERE key LIKE 'proposal/%' AND value IS NOT NULL`,
		"chain":            `UPDATE memy_values SET value=NULL WHERE key LIKE 'record/%' AND json_extract(value,'$.data.revision')=1`,
		"edge":             `UPDATE memy_values SET value=NULL WHERE key LIKE 'edge/record/%'`,
		"active":           `UPDATE memy_values SET value=CAST(json_set(value,'$.data.phase','expand') AS BLOB) WHERE key LIKE 'purge_job/%'`,
		"broken":           `UPDATE memy_values SET value=x'7b' WHERE key='epoch'`,
		"generation":       `UPDATE memy_generations SET generation=generation+1`,
	} {
		t.Run(name, func(t *testing.T) {
			want := memy.ErrSchema
			if name == "codec" {
				want = memy.ErrUnsupported
			}
			rejectChanged(t, src, a, query, want)
		})
	}
}

func rejectChanged(t *testing.T, src string, a approval, query string, want error) {
	// Arrange
	dir := t.TempDir()
	file := filepath.Join(dir, "old.db")
	dst := filepath.Join(dir, "out.db")
	b, err := os.ReadFile(src)
	requireOK(t, err)
	requireOK(t, os.WriteFile(file, b, 0600))
	db, err := connect(file, "mode=rw")
	requireOK(t, err)
	_, err = db.ExecContext(t.Context(), query)
	requireOK(t, err)
	requireOK(t, db.Close())
	a.Snapshot, err = checksum(file)
	requireOK(t, err)
	sentinel := filepath.Join(dir, "owned")
	requireOK(t, os.WriteFile(sentinel, []byte("keep"), 0600))
	// Act
	check, dryErr := migrate(t.Context(), file, "", a, nil)
	report, err := migrate(t.Context(), file, dst, a, nil)
	// Assert
	owned, ownedErr := os.ReadFile(sentinel)
	if !errors.Is(dryErr, want) || check != nil || report != nil || ownedErr != nil || string(owned) != "keep" {
		t.Errorf("dry=%v write=%v or unexpected side effect", dryErr, err)
	}
	sum, readErr := checksum(file)
	requireOK(t, readErr)
	if _, statErr := os.Stat(dst); !errors.Is(err, want) || !errors.Is(statErr, os.ErrNotExist) || sum != a.Snapshot {
		t.Fatalf("refusal=%v stat=%v", err, statErr)
	}
}

func checkInventory(t *testing.T, src, dst string, a approval) {
	t.Helper()
	old, err := readDB(t.Context(), src, 3)
	requireOK(t, err)
	fresh, err := readDB(t.Context(), dst, 4)
	requireOK(t, err)
	for _, scope := range a.Scopes {
		x, y := old[scope.Key()], fresh[scope.Key()]
		if len(x.values) != len(y.values) || y.generation != x.generation+10 {
			t.Fatal("wrong generation or inventory")
		}
		for j, r := range x.values {
			checkRow(t, r, y.values[j], a.Reviewed)
		}
	}
}
func checkRow(t *testing.T, r, next *row, at time.Time) {
	t.Helper()
	if r.key != next.key {
		t.Fatal("key changed")
	}
	if r.data == nil {
		if next.data != nil || next.version != r.version {
			t.Fatal("lost tombstone")
		}
		return
	}
	var d object
	requireOK(t, json.Unmarshal(r.data, &d))
	if text(d, "kind") == "acceptance" {
		if next.data != nil || next.version != r.version+1 {
			t.Fatal("approval survived")
		}
		return
	}
	var result object
	requireOK(t, json.Unmarshal(next.data, &result))
	want := r.version
	if strings.HasPrefix(r.key, "proposal/") && text(nested(d, "data"), "state") == "accepted" {
		deadline, err := time.Parse(time.RFC3339Nano, text(nested(d, "data"), "expires_at"))
		requireOK(t, err)
		nested(d, "data")["state"] = "proposed"
		if !deadline.IsZero() && !deadline.After(at) {
			nested(d, "data")["state"] = "expired"
		}
		want++
	}
	if !reflect.DeepEqual(d["data"], result["data"]) || next.version != want {
		t.Fatal("unexpected history or CAS")
	}
}

type transferEngine = memy.Engine[string, string, string]

func openTransferred(t *testing.T, path string, scope memy.Scope, sinks ...memy.Sink) (*transferEngine, *sqlite.Store) {
	t.Helper()
	db, err := sqlite.Open(t.Context(), path, sqlite.Options{})
	requireOK(t, err)
	t.Cleanup(func() { requireOK(t, db.Close()) })
	policy := reference.NewPolicy(func(a string) string { return a })
	policy.Grant(
		"owner",
		scope,
		"v1",
		memy.ActionRead,
		memy.ActionPropose,
		memy.ActionAccept,
		memy.ActionCommit,
		memy.ActionForget,
	)
	reg := reference.NewRegistry[string](memy.JSONCodec[string]{})
	for _, id := range []string{"source", "keep", "remove"} {
		requireOK(t, reg.Put(scope, memy.Source[string]{ID: id, Revision: "1", Reference: id}))
	}
	engine, err := memy.New(
		memy.Config[string, string, string]{
			Store: db,
			Sinks: sinks,
			Reintroduction: reference.ReintroductionFunc[string](
				func(context.Context, string, memy.Scope, memy.ReintroductionRequest) error { return nil },
			),
			Authority:      policy,
			Clock:          reference.NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			Sources:        reg,
			Retention:      reference.Retain[string]{Version: "ttl"},
			PayloadCodec:   memy.JSONCodec[string]{},
			ReferenceCodec: memy.JSONCodec[string]{},
		},
	)
	requireOK(t, err)
	return engine, db
}

func TestIntegrationTransferredProcess(t *testing.T) {
	dir := os.Getenv("MEMY_TRANSFER_TEST_DIR")
	if dir == "" {
		return
	}
	expected, err := os.ReadFile(filepath.Join(dir, "expected"))
	requireOK(t, err)
	decoder := json.NewDecoder(bytes.NewReader(expected))
	raw, err := os.ReadFile(filepath.Join(dir, "reconciliation"))
	requireOK(t, err)
	var report []summary
	requireOK(t, json.Unmarshal(raw, &report))
	for j := range 2 {
		var old memy.CommitRequest
		var receipt memy.CommitReceipt
		var pending memy.Acceptance
		var cursor string
		for _, v := range []any{&old, &receipt, &pending, &cursor} {
			requireOK(t, decoder.Decode(v))
		}
		if report[j].Scope != hash(pending.Scope) || report[j].Receipts[hash(old.OperationID)] != hash(receipt) {
			t.Fatal("receipt mapping")
		}
		verifyTransferred(t, filepath.Join(dir, "v4.db"), old, pending, cursor)
	}
}

func verifyTransferred(t *testing.T, path string, old memy.CommitRequest, pending memy.Acceptance, cursor string) {
	// Arrange
	ctx := t.Context()
	scope := pending.Scope
	e, db := openTransferred(t, path, scope)
	err := db.View(ctx, scope, func(b memy.Bucket) error {
		_, err := b.Scan(memy.ScanOptions{Limit: 1, MaxBytes: 1 << 20, Plan: "migration", Cursor: cursor})
		return err
	})
	if !errors.Is(err, memy.ErrStaleCursor) {
		t.Fatalf("cursor=%v", err)
	}
	record, err := e.Get(ctx, "owner", scope, "fact", memy.ReadOptions{})
	requireOK(t, err)
	if record.Revision != 2 || record.Payload != "second" {
		t.Fatal("lost correction")
	}
	for _, purpose := range []string{"support", "marketing"} {
		old.Acceptance.Purpose = "support"
		if _, err = e.Commit(ctx, "owner", scope, purpose, old); !errors.Is(err, memy.ErrConflict) {
			t.Fatalf("old operation: %v", err)
		}
	}
	err = db.Update(ctx, scope, func(b memy.Bucket) error {
		_, putErr := b.Put(key("acceptance", pending.ProposalID), 0, []byte("stale"))
		return putErr
	})
	if !errors.Is(err, memy.ErrConflict) {
		t.Fatalf("CAS: %v", err)
	}
	requireOK(t, db.View(ctx, scope, func(b memy.Bucket) error {
		value, getErr := b.Get(key("acceptance", pending.ProposalID))
		if value.Version != 2 || value.Data != nil {
			t.Fatalf("tombstone=%v", value)
		}
		return getErr
	}))
	req := old
	req.OperationID, req.RecordID, req.ProposalID = "fresh", "new", pending.ProposalID
	req.Acceptance = pending
	req.Acceptance.Purpose = "support"

	// Act
	denied, stale := e.Commit(ctx, "owner", scope, "support", req)
	req.Acceptance, err = e.Accept(
		ctx,
		"owner",
		scope,
		pending.ProposalID,
		pending.Digest,
		pending.ProposalRevision,
		"support",
	)
	requireOK(t, err)
	first, err := e.Commit(ctx, "owner", scope, "support", req)
	requireOK(t, err)
	requireOK(t, db.Close())
	e, db = openTransferred(t, path, scope)
	second, err := e.Commit(ctx, "owner", scope, "support", req)
	requireOK(t, err)

	// Assert
	if !errors.Is(stale, memy.ErrStaleAcceptance) || denied.CanonicalCommitted || first.Revision != 1 ||
		first != second {
		t.Fatal("invalid replay")
	}
	revokeTransferred(t, path, scope, e, db)
}

func revokeTransferred(t *testing.T, path string, scope memy.Scope, e *transferEngine, db *sqlite.Store) {
	t.Helper()
	ctx := t.Context()
	request := memy.ForgetRequest{
		OperationID:   "withdraw",
		Selector:      memy.Selector{Kind: memy.SelectSource, ID: "keep"},
		PolicyVersion: "v1",
		Reason:        "withdrawn",
		Limit:         256,
		MaxBytes:      1 << 20,
	}
	var receipt memy.PurgeReceipt
	for range 100 {
		var err error
		receipt, err = e.Forget(ctx, "owner", scope, "support", request)
		requireOK(t, err)
		if receipt.State == memy.PurgeComplete {
			break
		}
	}
	if receipt.State != memy.PurgeComplete {
		t.Fatal("incomplete cleanup")
	}
	requireOK(t, db.Close())
	index := reference.NewIndex[string]("transferred", nil)
	restored, reopened := openTransferred(t, path, scope, index)
	for _, id := range []string{"new", "other", "gone"} {
		_, err := restored.Get(ctx, "owner", scope, id, memy.ReadOptions{})
		if !errors.Is(err, memy.ErrRevoked) && !errors.Is(err, memy.ErrNotFound) {
			t.Fatalf("withdrawn=%v", err)
		}
	}
	_, err := restored.Get(ctx, "owner", scope, "fact", memy.ReadOptions{})
	requireOK(t, err)
	checkLateDelivery(t, restored, index, receipt)
	requireOK(t, reopened.Close())
}

type crashInput struct {
	Source   string   `json:"source"`
	Approval approval `json:"approval"`
	Half     int      `json:"half"`
}

func checkCrash(t *testing.T, src string, a approval, half int) {
	t.Helper()
	raw, err := json.Marshal(crashInput{src, a, half})
	requireOK(t, err)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIntegrationInterruptedTransfer$")
	cmd.Env = append(os.Environ(), "MEMY_TRANSFER_INTERRUPT=1")
	cmd.Stdin = bytes.NewReader(raw)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 73 {
		t.Fatalf("crash: %s %v", output, err)
	}
	if _, err = os.Stat(src + ".incomplete"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial published: %v", err)
	}
}

func TestIntegrationInterruptedTransfer(t *testing.T) {
	if os.Getenv("MEMY_TRANSFER_INTERRUPT") != "1" {
		return
	}
	var input crashInput
	requireOK(t, json.NewDecoder(os.Stdin).Decode(&input))
	_, err := migrate(t.Context(), input.Source, input.Source+".incomplete", input.Approval, func(n int) error {
		if n == input.Half {
			os.Exit(73)
		}
		return nil
	})
	t.Fatalf("never interrupted: %v", err)
}

func checkLateDelivery(t *testing.T, e *transferEngine, index *reference.Index[string], receipt memy.PurgeReceipt) {
	t.Helper()
	ctx := t.Context()
	batch := receipt.Batch
	scope := batch.Scope
	// Arrange
	fence, err := e.Reintroduce(
		ctx,
		"owner",
		scope,
		"support",
		memy.ReintroductionRequest{
			OperationID:   "readmit",
			Selector:      batch.Selector,
			ExpectedEpoch: batch.Epoch,
			PolicyVersion: "v1",
		},
	)
	requireOK(t, err)
	p, err := e.Remember(
		ctx,
		"owner",
		scope,
		"post-transfer",
		"support",
		memy.Suggestion[string, string]{
			Payload:   "fresh",
			Sources:   []memy.Source[string]{{ID: "keep", Revision: "1", Reference: "keep"}},
			Extractor: "manual",
			Evidence:  "review",
		},
	)
	requireOK(t, err)
	a, err := e.Accept(ctx, "owner", scope, p.ID, p.Digest, p.Revision, "support")
	requireOK(t, err)
	r, err := e.Commit(
		ctx,
		"owner",
		scope,
		"support",
		memy.CommitRequest{
			OperationID: "post-transfer-write",
			RecordID:    "readmitted",
			ProposalID:  p.ID,
			Acceptance:  a,
			Reconcile:   memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolver", Basis: "review"},
		},
	)
	requireOK(t, err)
	requireOK(
		t,
		e.WithDerivedWrite(
			ctx,
			"owner",
			fence,
			"support",
			[]memy.RevisionRef{{RecordID: r.RecordID, Revision: r.Revision}},
			func(c context.Context) error {
				return index.Stage(c, fence, memy.Candidate{RecordID: r.RecordID, Revision: r.Revision})
			},
		),
	)
	requireOK(t, index.Acknowledge(ctx, fence, r.Visibility))

	// Act
	ack, err := index.Purge(ctx, batch)
	requireOK(t, err)
	fact, err := e.Get(ctx, "owner", scope, r.RecordID, memy.ReadOptions{Purpose: "support"})
	requireOK(t, err)
	result, err := memy.Recall(
		ctx,
		e,
		"owner",
		scope,
		r.RecordID,
		index,
		memy.ScoreRanker[string, string]{},
		memy.RecallOptions{Search: memy.SearchOptions{MaxCandidates: 5}, Limit: 5},
	)
	requireOK(t, err)

	// Assert
	if ack != (memy.PurgeAck{OperationID: batch.OperationID, Epoch: batch.Epoch, Chunk: batch.Chunk, Sink: index.Name()}) ||
		fact.Payload != "fresh" ||
		len(result.Records) != 1 ||
		result.Records[0].Record.Payload != "fresh" {
		t.Fatal("late delivery after migration")
	}
}

func checkRelations(t *testing.T, src string, a approval) {
	t.Helper()
	const recount = "; UPDATE memy_generations SET generation=(SELECT sum(version) FROM memy_values WHERE scope=memy_generations.scope)"
	for name, query := range map[string]string{
		"both_edges":        "DELETE FROM memy_values WHERE key LIKE 'edge/%' AND value IS NULL" + recount,
		"proposal_cas":      "UPDATE memy_values SET version=1 WHERE key LIKE 'proposal/%' AND json_extract(value,'$.data.state')='accepted'" + recount,
		"wrong_index":       "DROP INDEX memy_live_keys; CREATE INDEX memy_live_keys ON memy_values(version)",
		"proof_root":        "UPDATE memy_values SET value=CAST(json_set(value,'$.data.root',printf('%064d',0)) AS BLOB) WHERE key LIKE 'purge_work/%/evidence/%'",
		"moved_proposal":    "UPDATE memy_values SET key='proposal/'||printf('%064d',0) WHERE key LIKE 'proposal/%' AND value IS NULL",
		"duplicate_creator": "UPDATE memy_values AS a SET value=(SELECT value FROM memy_values WHERE scope=a.scope AND key LIKE 'operation/21b6%') WHERE key LIKE 'operation/07838%'",
		"shifted_versions":  "UPDATE memy_values SET version=CASE WHEN key='epoch' THEN version-1 ELSE version+1 END WHERE key='epoch' OR key LIKE 'operation/07838%'",
		"sweep_digest":      "UPDATE memy_values SET value=CAST(json_set(value,'$.data.digest','xyz') AS BLOB) WHERE key LIKE 'sweep_job/%'",
		"sweep_cursor":      "UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',printf('%4097s','x')) AS BLOB) WHERE key LIKE 'sweep_job/%'",
		"operation_missing": "DELETE FROM memy_values WHERE key LIKE 'operation/%' AND json_extract(value,'$.data.action')='remember'" + recount,
		"repeat_proposal":   "UPDATE memy_values SET value=CAST(json_insert(value,'$.data.proposals[#]',json_extract(value,'$.data.proposals[0]')) AS BLOB) WHERE json_extract(value,'$.data.action')='remember'",
		"deleted_edge":      "DELETE FROM memy_values WHERE key LIKE 'edge/record/%' AND value IS NULL" + recount,
		"lost_proof":        "DELETE FROM memy_values WHERE key LIKE 'purge_work/%/evidence/%'" + recount,
		"operation_cas":     "UPDATE memy_values SET version=version+1 WHERE key LIKE 'operation/%'" + recount,
		"head_cas":          "UPDATE memy_values SET version=1 WHERE key LIKE 'head/%'" + recount,
		"transition":        "UPDATE memy_values SET value=CAST(json_set(value,'$.data.state','active','$.data.transitions',null) AS BLOB) WHERE json_extract(value,'$.data.state')='superseded'",
		"self":              "UPDATE memy_values SET value=CAST(json_set(value,'$.data.reconciliation.related[0].revision',2) AS BLOB) WHERE json_extract(value,'$.data.reconciliation.mode')='supersede'",
		"duplicate":         "UPDATE memy_values SET value=CAST(json_set(value,'$.data.reconciliation.mode','duplicate','$.data.reconciliation.related',json_array(json_object('record_id','fact','revision',2))) AS BLOB) WHERE json_extract(value,'$.data.id')='other'",
		"clock":             "UPDATE memy_values SET value=CAST(json_set(value,'$.data.recorded_at','2024-01-01T00:00:00Z') AS BLOB) WHERE key='epoch'",
		"revoked_clock":     "UPDATE memy_values SET value=CAST(json_set(value,'$.data.recorded_at','2024-01-01T00:00:00Z') AS BLOB) WHERE json_extract(value,'$.data.state')='revoked'",
		"after":             "UPDATE memy_values SET value=CAST(json_set(value,'$.data.after',printf('%4097s','x')) AS BLOB) WHERE key LIKE 'purge_job/%'",
		"pk":                "ALTER TABLE memy_generations RENAME TO old_gen; CREATE TABLE memy_generations(scope TEXT NOT NULL,generation INTEGER NOT NULL); INSERT INTO memy_generations SELECT * FROM old_gen; DROP TABLE old_gen",
	} {
		t.Run(name, func(t *testing.T) { rejectChanged(t, src, a, query, memy.ErrSchema) })
	}
}
