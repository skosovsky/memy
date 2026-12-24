package envelope_test

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
	"github.com/skosovsky/memy/reference"
)

// The final body of examples/retrieval: a is selected, b and c are omitted.
//
//go:embed testdata/retrieval.json
var retrieval []byte

const limit = 4096

type incident struct {
	Service   string `json:"service"`
	Procedure string `json:"procedure"`
}
type section struct {
	Document int    `json:"document"`
	Section  string `json:"section"`
}
type result = memy.ProjectedRecallResult[incident, section]

func scope() memy.Scope { return memy.Scope{Tenant: "demo", Namespace: "runbooks", Subject: "oncall"} }
func ref(id string) memy.RevisionRef {
	return memy.RevisionRef{RecordID: id, Revision: 1}
}
func refs(ids ...string) []memy.RevisionRef {
	list := make([]memy.RevisionRef, 0, len(ids))
	for _, id := range ids {
		list = append(list, ref(id))
	}
	return list
}
func recalled(t *testing.T) result {
	t.Helper()
	var value result
	if err := json.Unmarshal(retrieval, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func omissionsOnly(t *testing.T) result {
	t.Helper()
	value := recalled(t)
	value.Projections = []memy.Projection[incident, section]{}
	value.Omissions = append(value.Omissions, memy.BudgetOmission{Ref: ref("a"), Reason: memy.OmittedBudget})
	return value
}

func TestPrepareKeepsMeasuredBodyAndEveryRevision(t *testing.T) {
	// Arrange.
	value := recalled(t)
	measured, err := reference.JSONPacking[incident, section]{}.Measure(context.Background(), value)
	if err != nil {
		t.Fatal(err)
	}
	value.Budget = memy.BudgetUsage{Unit: "bytes/json", Used: measured, Limit: measured, Exact: true}
	// Act.
	first, err := envelope.PrepareJSON(scope(), value, len(retrieval))
	if err != nil {
		t.Fatal(err)
	}
	second, err := envelope.PrepareJSON(scope(), value, len(retrieval))
	if err != nil {
		t.Fatal(err)
	}
	// Change everything the caller still owns, including the first copy.
	value.Projections[0].RecordID, value.Projections[0].Provenance.Losses[0] = "changed", "changed"
	value.Projections[0].Retrieval.Signals[0].Rank = 9
	value.Omissions[0].Ref, value.Coverage[0].Backend = ref("changed"), "changed"
	first.Data[0], first.Lineage[0] = 'x', ref("changed")
	// Assert.
	if len(retrieval) != 1494 || measured != 1494 || !bytes.Equal(second.Data, retrieval) {
		t.Fatalf("measured=%d body=%s", measured, second.Data)
	}
	if !slices.Equal(second.Lineage, refs("a", "b", "c")) {
		t.Fatalf("lineage=%v", second.Lineage)
	}
}

func TestValidateReturnsWholeResult(t *testing.T) {
	// Arrange.
	data := bytes.Clone(retrieval)
	lineage := refs("c", "a", "b")
	// Act.
	got, err := envelope.ValidateJSON[incident, section](scope(), lineage, data, len(data))
	// Assert.
	if err != nil || !reflect.DeepEqual(got, recalled(t)) {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	if !bytes.Equal(data, retrieval) || !slices.Equal(lineage, refs("c", "a", "b")) {
		t.Fatal("input changed")
	}
}

func TestOmissionsAloneNeedTheScopeOfTheHost(t *testing.T) {
	// Arrange.
	prepared, err := envelope.PrepareJSON(scope(), omissionsOnly(t), limit)
	if err != nil {
		t.Fatal(err)
	}
	other := scope()
	other.Subject = "other"
	// Act.
	got, err := envelope.ValidateJSON[incident, section](scope(), prepared.Lineage, prepared.Data, limit)
	_, foreignErr := envelope.ValidateJSON[incident, section](other, prepared.Lineage, prepared.Data, limit)
	// Assert: the body names no scope, so only the artifact key can tell them apart.
	if err != nil || len(got.Projections) != 0 || len(got.Omissions) != 3 ||
		!slices.Equal(prepared.Lineage, refs("b", "c", "a")) {
		t.Fatalf("prepared=%v result=%+v err=%v", prepared.Lineage, got, err)
	}
	if foreignErr != nil || strings.Contains(string(prepared.Data), scope().Subject) {
		t.Fatalf("the contract of scope-less bodies changed: %v", foreignErr)
	}
}

func TestPrepareRefusesUnsuitableResult(t *testing.T) {
	foreign := scope()
	foreign.Tenant = "foreign"
	for name, test := range map[string]struct {
		scope memy.Scope
		limit int
		want  error
		edit  func(*result)
	}{
		"invalid scope":  {memy.Scope{}, limit, memy.ErrInvalid, func(*result) {}},
		"no limit":       {scope(), 0, memy.ErrInvalid, func(*result) {}},
		"negative limit": {scope(), -1, memy.ErrInvalid, func(*result) {}},
		"over limit":     {scope(), len(retrieval) - 1, memy.ErrBudget, func(*result) {}},
		"foreign scope":  {foreign, limit, memy.ErrScopeViolation, func(*result) {}},
		"no revision":    {scope(), limit, memy.ErrInvalid, func(r *result) { *r = result{Coverage: r.Coverage} }},
		"repeated projection": {scope(), limit, memy.ErrInvalid, func(r *result) {
			r.Projections, r.Omissions = append(r.Projections, r.Projections[0]), r.Omissions[:1]
		}},
		"repeated omission":    {scope(), limit, memy.ErrInvalid, func(r *result) { r.Omissions[1].Ref = ref("b") }},
		"selected and omitted": {scope(), limit, memy.ErrInvalid, func(r *result) { r.Omissions[1].Ref = ref("a") }},
		"dropped omission":     {scope(), limit, memy.ErrInvalid, func(r *result) { r.Omissions = r.Omissions[:1] }},
		"invalid revision":     {scope(), limit, memy.ErrInvalid, func(r *result) { r.Omissions[0].Ref.Revision = 0 }},
		"invalid reason":       {scope(), limit, memy.ErrInvalid, func(r *result) { r.Omissions[0].Reason = "other" }},
		"no evidence":          {scope(), limit, memy.ErrInvalid, func(r *result) { r.Projections[0].Retrieval = nil }},
		"replaced text": {scope(), limit, memy.ErrInvalid, func(r *result) {
			r.Projections[0].Output.Procedure = "\xff"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			value := recalled(t)
			test.edit(&value)
			// Act.
			got, err := envelope.PrepareJSON(test.scope, value, test.limit)
			// Assert.
			if !errors.Is(err, test.want) || got.Data != nil || got.Lineage != nil ||
				(errors.Is(test.want, memy.ErrBudget) && errors.Is(err, memy.ErrInvalid)) {
				t.Fatalf("copy=%+v err=%v", got, err)
			}
		})
	}
}

// An output that cannot be read back would only fail after a restart.
func TestPrepareRefusesOutputWithoutDecoding(t *testing.T) {
	// Arrange.
	source := recalled(t)
	projection := memy.Projection[error, section]{
		Output: errors.New("hidden"), Provenance: source.Projections[0].Provenance, Scope: scope(),
		RecordID: "a", Revision: 1, State: memy.Active, Trust: "data", CacheKey: source.Projections[0].CacheKey,
		Reconciliation:         source.Projections[0].Reconciliation,
		AuthorityPolicyVersion: "authority/v1", Retrieval: source.Projections[0].Retrieval,
	}
	value := memy.ProjectedRecallResult[error, section]{
		Projections: []memy.Projection[error, section]{projection},
		Coverage:    source.Coverage, Progress: source.Progress, Omissions: source.Omissions,
	}
	// Act.
	got, err := envelope.PrepareJSON(scope(), value, limit)
	// Assert.
	if !errors.Is(err, memy.ErrInvalid) || got.Data != nil {
		t.Fatalf("copy=%+v err=%v", got, err)
	}
}

func TestValidateRefusesBadLineage(t *testing.T) {
	next := ref("b")
	next.Revision = 2
	for name, lineage := range map[string][]memy.RevisionRef{
		"empty":          nil,
		"lost omission":  refs("a", "b"),
		"lost selection": refs("b", "c"),
		"extra":          refs("a", "b", "c", "d"),
		"repeated":       refs("a", "b", "c", "c"),
		"repeated once":  refs("a", "b", "b"),
		"replaced":       refs("a", "b", "d"),
		"other revision": {ref("a"), next, ref("c")},
	} {
		t.Run(name, func(t *testing.T) {
			// Act.
			got, err := envelope.ValidateJSON[incident, section](scope(), lineage, retrieval, limit)
			// Assert.
			if !errors.Is(err, memy.ErrSchema) || !reflect.DeepEqual(got, result{}) {
				t.Fatalf("result=%+v err=%v", got, err)
			}
		})
	}
}

func TestValidateRefusesBadCall(t *testing.T) {
	foreign := scope()
	foreign.Subject = "foreign"
	for name, test := range map[string]struct {
		scope memy.Scope
		limit int
		want  error
	}{
		"invalid scope": {memy.Scope{}, limit, memy.ErrInvalid},
		"no limit":      {scope(), 0, memy.ErrInvalid},
		"over limit":    {scope(), len(retrieval) - 1, memy.ErrBudget},
		"foreign scope": {foreign, limit, memy.ErrScopeViolation},
	} {
		t.Run(name, func(t *testing.T) {
			// Act.
			got, err := envelope.ValidateJSON[incident, section](test.scope, refs("a", "b", "c"), retrieval, test.limit)
			// Assert.
			if !errors.Is(err, test.want) || !reflect.DeepEqual(got, result{}) {
				t.Fatalf("result=%+v err=%v", got, err)
			}
		})
	}
	// The limit applies before decoding: even a broken body reports its size.
	if _, err := envelope.ValidateJSON[incident, section](
		scope(), refs("a"), []byte(strings.Repeat("{", limit+1)), limit,
	); !errors.Is(err, memy.ErrBudget) {
		t.Fatalf("size err=%v", err)
	}
}

// Every edit keeps the declared lineage, so only the body can give it away.
func TestValidateRefusesChangedBody(t *testing.T) {
	const omissionB = `{"ref":{"record_id":"b","revision":1},"reason":"budget"}`
	const signal = `"signals":[{"backend":"dense","rank":2`
	for name, edit := range map[string][2]string{
		"foreign scope":           {`"subject":"oncall"`, `"subject":"foreign"`},
		"invalid reason":          {`"reason":"budget"`, `"reason":"revoked"`},
		"empty reason":            {`"reason":"budget"`, `"reason":""`},
		"missing reason":          {`,"reason":"budget"`, ``},
		"lost omission":           {omissionB + ",", ""},
		"repeated omission":       {omissionB, omissionB + "," + omissionB},
		"selected and omitted":    {omissionB, strings.Replace(omissionB, `"b"`, `"a"`, 1)},
		"other revision":          {`"b","revision":1`, `"b","revision":2`},
		"zero revision":           {`"b","revision":1`, `"b","revision":0`},
		"no omissions":            {`,"omissions":[` + omissionB, `,"omissions":[],"x":[` + omissionB},
		"hidden by case":          {`"omissions":[`, `"OMISSIONS":[],"omissions":[`},
		"renamed by case":         {`"omissions":[`, `"Omissions":[`},
		"repeated field":          {`"omissions":[`, `"omissions":[],"omissions":[`},
		"repeated record":         {`"record_id":"a"`, `"record_id":"z","record_id":"a"`},
		"unknown field":           {`{"projections"`, `{"extra":1,"projections"`},
		"unknown inner field":     {`"trust":"data"`, `"trust":"data","extra":1`},
		"unknown output field":    {`"service":"payments"`, `"service":"payments","extra":1`},
		"repeated output field":   {`"service":"payments"`, `"service":"x","service":"payments"`},
		"unknown reference field": {`"document":42`, `"document":42,"extra":1`},
		"unknown state":           {`"state":"active"`, `"state":"revoked"`},
		"raised trust":            {`"trust":"data"`, `"trust":"system"`},
		"missing trust":           {`"trust":"data",`, ``},
		"missing expiry":          {`"expires_at":"2026-10-07T00:00:00Z",`, ``},
		"broken cache key":        {`"cache_key":"d6`, `"cache_key":"zz`},
		"no policy version":       {`"authority_policy_version":"authority/v1"`, `"authority_policy_version":""`},
		"no sources":              {`"sources":[{`, `"sources":[],"x":[{`},
		"empty source":            {`{"id":"runbook"`, `{"id":""`},
		"no extractor":            {`"extractor":"operator/v1"`, `"extractor":""`},
		"no evidence text":        {`"evidence":"approved runbook excerpt"`, `"evidence":""`},
		"broken lineage":          {`"lineage":null`, `"lineage":[{"record_id":"","revision":1}]`},
		"broken related":          {`"related":null`, `"related":[{"record_id":"x","revision":0}]`},
		"unknown mode":            {`"mode":"append"`, `"mode":"other"`},
		"no reconciliation":       {`"reconciliation":{`, `"reconciliation":null,"x":{`},
		"zero rank":               {signal, strings.Replace(signal, `"rank":2`, `"rank":0`, 1)},
		"unknown backend":         {signal, strings.Replace(signal, "dense", "other", 1)},
		"repeated backend":        {signal, strings.Replace(signal, "dense", "sparse", 1)},
		"no signals":              {`"signals":[{`, `"signals":[],"x":[{`},
		"value without presence":  {`"present":true,"value":0.89`, `"present":false,"value":0.89`},
		"unknown coverage":        {`"backend":"dense","status":"eventual"`, `"backend":"dense","status":"other"`},
		"repeated coverage":       {`"coverage":[{"backend":"dense"`, `"coverage":[{"backend":"sparse"`},
		"lost progress":           {`"canonical_checked":4,`, ``},
		"wrong progress":          {`"canonical_filtered":1`, `"canonical_filtered":0`},
		"negative progress":       {`"canonical_filtered":1,"ranking_omitted":0`, `"canonical_filtered":2,"ranking_omitted":-1`},
		"space":                   {`{"projections":`, `{"projections": `},
		"escaped name":            {`"omissions":[`, `"omission\u0073":[`},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			data := bytes.Replace(retrieval, []byte(edit[0]), []byte(edit[1]), 1)
			if bytes.Equal(data, retrieval) {
				t.Fatal("edit does not apply")
			}
			// Act.
			got, err := envelope.ValidateJSON[incident, section](scope(), refs("a", "b", "c"), data, limit)
			// Assert.
			want := memy.ErrSchema
			if name == "foreign scope" {
				want = memy.ErrScopeViolation
			}
			if !errors.Is(err, want) || !reflect.DeepEqual(got, result{}) {
				t.Fatalf("result=%+v err=%v", got, err)
			}
		})
	}
}

func TestValidateRefusesBrokenText(t *testing.T) {
	for name, data := range map[string]string{
		"empty":        "",
		"null":         "null",
		"array":        "[]",
		"truncated":    string(retrieval[:len(retrieval)-1]),
		"trailing":     string(retrieval) + "{}",
		"new line":     string(retrieval) + "\n",
		"invalid utf8": strings.Replace(string(retrieval), "queue", "\xff", 1),
		"surrogate":    strings.Replace(string(retrieval), "queue", `\ud800`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			// Act.
			got, err := envelope.ValidateJSON[incident, section](scope(), refs("a", "b", "c"), []byte(data), limit)
			// Assert.
			if !errors.Is(err, memy.ErrSchema) || !reflect.DeepEqual(got, result{}) {
				t.Fatalf("result=%+v err=%v", got, err)
			}
		})
	}
}

// Losing a revision from the body and the declared list together must also fail.
func TestValidateRefusesConsistentLoss(t *testing.T) {
	// Arrange.
	data := bytes.Replace(retrieval, []byte(`{"ref":{"record_id":"b","revision":1},"reason":"budget"},`), nil, 1)
	// Act.
	_, err := envelope.ValidateJSON[incident, section](scope(), refs("a", "c"), data, limit)
	// Assert.
	if len(data) == len(retrieval) || !errors.Is(err, memy.ErrSchema) {
		t.Fatalf("len=%d err=%v", len(data), err)
	}
}
