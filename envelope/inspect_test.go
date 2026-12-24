package envelope_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
)

// Each edit breaks one guarantee of RecallProjected and leaves well-formed JSON.
// Lineage follows the body, so no other check can find it.
func inconsistent() map[string]func(*result) {
	projection := func(edit func(*memy.Projection[incident, section])) func(*result) {
		return func(r *result) { edit(&r.Projections[0]) }
	}
	evidence := func(edit func(*memy.RetrievalEvidence)) func(*result) {
		return func(r *result) { edit(r.Projections[0].Retrieval) }
	}
	return map[string]func(*result){
		"repeated omission": func(r *result) { r.Omissions[1] = r.Omissions[0] },
		"selected twice": func(r *result) {
			r.Projections = append(r.Projections, r.Projections[0])
			r.Omissions = r.Omissions[:1]
		},
		"selected and omitted":  func(r *result) { r.Omissions[0].Ref = ref("a") },
		"unnamed omission":      func(r *result) { r.Omissions[0].Ref.RecordID = " " },
		"revision out of range": func(r *result) { r.Omissions[0].Ref.Revision = memy.MaxVersion + 1 },
		"unknown reason":        func(r *result) { r.Omissions[0].Reason = "Budget" },
		"no coverage":           func(r *result) { r.Projections, r.Coverage, r.Progress.RankingOmitted = nil, nil, 1 },
		"too much coverage": func(r *result) {
			for i := range memy.MaxSearchBackends {
				r.Coverage = append(r.Coverage, memy.Coverage{Backend: strconv.Itoa(i), Status: "ready"})
			}
		},
		"unnamed coverage":    func(r *result) { r.Coverage = append(r.Coverage, memy.Coverage{Status: "ready"}) },
		"repeated coverage":   func(r *result) { r.Coverage = append(r.Coverage, r.Coverage[0]) },
		"unknown status":      func(r *result) { r.Coverage[0].Status = "Ready" },
		"unavailable backend": func(r *result) { r.Coverage[0].Status = "unavailable" },
		"unchecked candidate": func(r *result) { r.Progress.ReturnedCandidates++ },
		"unfiltered candidate": func(r *result) {
			r.Progress.ReturnedCandidates++
			r.Progress.CanonicalChecked++
		},
		"negative filtered": func(r *result) { r.Progress.CanonicalFiltered, r.Progress.RankingOmitted = -1, 2 },
		"negative omitted":  func(r *result) { r.Progress.CanonicalFiltered, r.Progress.RankingOmitted = 2, -1 },
		"wrapped sum": func(r *result) {
			r.Progress = memy.RecallProgress{
				ReturnedCandidates: 1, CanonicalChecked: 1, CanonicalFiltered: math.MaxInt, RankingOmitted: math.MaxInt,
			}
		},
		"too many candidates": func(r *result) {
			r.Progress.ReturnedCandidates = memy.MaxSearchCandidates + 1
			r.Progress.CanonicalChecked = memy.MaxSearchCandidates + 1
			r.Progress.CanonicalFiltered = memy.MaxSearchCandidates + 1 - 3
		},
		"superseded":     projection(func(p *memy.Projection[incident, section]) { p.State = memy.Superseded }),
		"other trust":    projection(func(p *memy.Projection[incident, section]) { p.Trust = "instruction" }),
		"no cache key":   projection(func(p *memy.Projection[incident, section]) { p.CacheKey = "" }),
		"wrong key text": projection(func(p *memy.Projection[incident, section]) { p.CacheKey = "z" + p.CacheKey[1:] }),
		"short key":      projection(func(p *memy.Projection[incident, section]) { p.CacheKey = p.CacheKey[2:] }),
		"no policy":      projection(func(p *memy.Projection[incident, section]) { p.AuthorityPolicyVersion = "" }),
		"no sources":     projection(func(p *memy.Projection[incident, section]) { p.Provenance.Sources = nil }),
		"unnamed source": projection(func(p *memy.Projection[incident, section]) { p.Provenance.Sources[0].ID = "" }),
		"unversioned source": projection(func(p *memy.Projection[incident, section]) {
			p.Provenance.Sources[0].Revision = ""
		}),
		"no extractor":  projection(func(p *memy.Projection[incident, section]) { p.Provenance.Extractor = "" }),
		"no basis text": projection(func(p *memy.Projection[incident, section]) { p.Provenance.Evidence = "" }),
		"broken lineage": projection(func(p *memy.Projection[incident, section]) {
			p.Provenance.Lineage = []memy.RevisionRef{{RecordID: "x"}}
		}),
		"no reconciliation": projection(func(p *memy.Projection[incident, section]) { p.Reconciliation = nil }),
		"no basis":          projection(func(p *memy.Projection[incident, section]) { p.Reconciliation.Basis = "" }),
		"no resolver": projection(
			func(p *memy.Projection[incident, section]) { p.Reconciliation.PolicyVersion = "" },
		),
		"unknown mode": projection(func(p *memy.Projection[incident, section]) { p.Reconciliation.Mode = "" }),
		"broken append": projection(func(p *memy.Projection[incident, section]) {
			p.Reconciliation.Related = []memy.RevisionRef{{RecordID: "x"}}
		}),
		"nothing superseded": projection(
			func(p *memy.Projection[incident, section]) { p.Reconciliation.Mode = memy.Supersede },
		),
		"broken supersede": projection(func(p *memy.Projection[incident, section]) {
			p.Reconciliation.Mode, p.Reconciliation.Related = memy.Supersede, []memy.RevisionRef{{RecordID: "x"}}
		}),
		"no evidence":      projection(func(p *memy.Projection[incident, section]) { p.Retrieval = nil }),
		"absent score":     evidence(func(e *memy.RetrievalEvidence) { e.Score.Present = false }),
		"no signals":       evidence(func(e *memy.RetrievalEvidence) { e.Signals = nil }),
		"foreign signal":   evidence(func(e *memy.RetrievalEvidence) { e.Signals[0].Backend = "other" }),
		"repeated signal":  evidence(func(e *memy.RetrievalEvidence) { e.Signals[0].Backend = e.Signals[1].Backend }),
		"unranked signal":  evidence(func(e *memy.RetrievalEvidence) { e.Signals[0].Rank = 0 }),
		"absent in signal": evidence(func(e *memy.RetrievalEvidence) { e.Signals[0].Score.Present = false }),
	}
}

func TestInconsistentResultIsRefusedBothWays(t *testing.T) {
	const large = 1 << 16
	for name, edit := range inconsistent() {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			value := recalled(t)
			edit(&value)
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			var lineage []memy.RevisionRef
			for _, p := range value.Projections {
				lineage = append(lineage, memy.RevisionRef{RecordID: p.RecordID, Revision: p.Revision})
			}
			for _, omission := range value.Omissions {
				lineage = append(lineage, omission.Ref)
			}
			// Act.
			prepared, prepareErr := envelope.PrepareJSON(scope(), value, large)
			_, validateErr := envelope.ValidateJSON[incident, section](scope(), lineage, data, large)
			// Assert.
			if !errors.Is(prepareErr, memy.ErrInvalid) || errors.Is(prepareErr, memy.ErrSchema) ||
				prepared.Data != nil {
				t.Fatalf("prepare err=%v", prepareErr)
			}
			if !errors.Is(validateErr, memy.ErrSchema) {
				t.Fatalf("validate err=%v", validateErr)
			}
		})
	}
}

// A body without revisions agrees with an empty list, but nothing could revoke it.
func TestBodyWithoutRevisionsIsRefused(t *testing.T) {
	// Arrange.
	value := recalled(t)
	value.Projections, value.Omissions = nil, nil
	value.Progress = memy.RecallProgress{}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	// Act.
	prepared, prepareErr := envelope.PrepareJSON(scope(), value, len(data))
	_, validateErr := envelope.ValidateJSON[incident, section](scope(), nil, data, len(data))
	// Assert.
	if !errors.Is(prepareErr, memy.ErrInvalid) || prepared.Data != nil || !errors.Is(validateErr, memy.ErrSchema) {
		t.Fatalf("prepare=%v validate=%v", prepareErr, validateErr)
	}
}

// The decoder matches names without case, so the typed value would hide these.
func TestHiddenFieldsInsideHostTypesAreRefused(t *testing.T) {
	// Arrange.
	value := recalled(t)
	body, err := envelope.PrepareJSON(scope(), value, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"other case and value":   {`"service":"payments"`, `"SERVICE":"injected","service":"payments"`},
		"repeated in other case": {`"service":"payments"`, `"service":"payments","Service":"payments"`},
		"other case":             {`"service":"payments"`, `"Service":"payments"`},
		"missing":                {`"service":"payments",`, ``},
		"source reference":       {`"document":42`, `"Document":7,"document":42`},
		"unknown":                {`"service":"payments"`, `"service":"payments","x":1`},
	} {
		t.Run(name, func(t *testing.T) {
			changed := bytes.Replace(body.Data, []byte(edit[0]), []byte(edit[1]), 1)
			if bytes.Equal(changed, body.Data) {
				t.Fatal("edit does not apply")
			}
			// Act.
			got, validateErr := envelope.ValidateJSON[incident, section](scope(), body.Lineage, changed, 1<<16)
			// Assert.
			if !errors.Is(validateErr, memy.ErrSchema) || got.Projections != nil {
				t.Fatalf("err=%v", validateErr)
			}
		})
	}
}

// A host may keep a struct in an interface. Decoding returns a map with another key order.
func TestKeyOrderOfAnInterfaceIsNotDamage(t *testing.T) {
	// Arrange.
	typed := recalled(t)
	value := memy.ProjectedRecallResult[any, any]{
		Coverage: typed.Coverage, Progress: typed.Progress, Omissions: typed.Omissions,
	}
	raw, err := json.Marshal(typed)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	value.Projections[0].Output = struct {
		Z int     `json:"z"`
		A float64 `json:"a"`
	}{Z: 1 << 60, A: 1.5}
	// Act.
	body, prepareErr := envelope.PrepareJSON(scope(), value, 1<<16)
	_, validateErr := envelope.ValidateJSON[any, any](scope(), body.Lineage, body.Data, 1<<16)
	// Assert.
	if prepareErr != nil || validateErr != nil ||
		!bytes.Contains(body.Data, []byte(`{"z":1152921504606846976,"a":1.5}`)) {
		t.Fatalf("prepare=%v validate=%v body=%s", prepareErr, validateErr, body.Data)
	}
}

// A host chooses its reaction by the error, so each refusal belongs to one class.
func TestRefusalHasOneClass(t *testing.T) {
	// Arrange.
	value := recalled(t)
	body, err := envelope.PrepareJSON(scope(), value, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(from, to string) []byte { return bytes.Replace(body.Data, []byte(from), []byte(to), 1) }
	foreign := scope()
	foreign.Subject = "other"
	for name, test := range map[string]struct {
		scope memy.Scope
		data  []byte
		limit int
		want  error
	}{
		"unknown field":  {scope(), edit(`"service":"payments"`, `"service":"payments","x":1`), 1 << 16, memy.ErrSchema},
		"repeated field": {scope(), edit(`"service":"payments"`, `"service":"x","service":"payments"`), 1 << 16, memy.ErrSchema},
		"wrong type":     {scope(), edit(`"service":"payments"`, `"service":7`), 1 << 16, memy.ErrSchema},
		"broken escape":  {scope(), edit(`"service":"payments"`, `"service":"\ud800"`), 1 << 16, memy.ErrSchema},
		"truncated":      {scope(), body.Data[:100], 1 << 16, memy.ErrSchema},
		"empty":          {scope(), nil, 1 << 16, memy.ErrSchema},
		"too large":      {scope(), body.Data, len(body.Data) - 1, memy.ErrBudget},
		"no limit":       {scope(), body.Data, 0, memy.ErrInvalid},
		"no scope":       {memy.Scope{}, body.Data, 1 << 16, memy.ErrInvalid},
		"foreign scope":  {foreign, body.Data, 1 << 16, memy.ErrScopeViolation},
	} {
		t.Run(name, func(t *testing.T) {
			// Act.
			_, validateErr := envelope.ValidateJSON[incident, section](test.scope, body.Lineage, test.data, test.limit)
			// Assert.
			for _, class := range []error{memy.ErrSchema, memy.ErrInvalid, memy.ErrBudget, memy.ErrScopeViolation} {
				if errors.Is(validateErr, class) != errors.Is(test.want, class) {
					t.Errorf("class %q: %v", class, validateErr)
				}
			}
		})
	}
}

// faulty is a host type whose own decoder fails with an unrelated engine error.
type faulty struct{}

func (faulty) MarshalJSON() ([]byte, error) { return []byte(`{}`), nil }
func (*faulty) UnmarshalJSON([]byte) error  { return memy.ErrUnavailable }

func TestUnreadableResultIsInvalidOnly(t *testing.T) {
	// Arrange.
	value := recalled(t)
	result := memy.ProjectedRecallResult[faulty, section]{
		Coverage: value.Coverage, Progress: value.Progress, Omissions: value.Omissions,
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var generic memy.ProjectedRecallResult[any, section]
	if err = json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	p := generic.Projections[0]
	result.Projections = []memy.Projection[faulty, section]{{
		Provenance: p.Provenance, Scope: p.Scope, RecordID: p.RecordID, Revision: p.Revision, State: p.State,
		Trust: p.Trust, CacheKey: p.CacheKey, AuthorityPolicyVersion: p.AuthorityPolicyVersion,
		Reconciliation: p.Reconciliation, Retrieval: p.Retrieval,
	}}
	// Act.
	body, err := envelope.PrepareJSON(scope(), result, 1<<16)
	// Assert.
	if !errors.Is(err, memy.ErrInvalid) || errors.Is(err, memy.ErrSchema) || errors.Is(err, memy.ErrUnavailable) ||
		body.Data != nil {
		t.Fatalf("err=%v", err)
	}
}
