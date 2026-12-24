package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/skosovsky/memy"
)

//go:embed testdata/v3.json
var contract []byte

const (
	fieldLineage      = "lineage"
	kindSource        = "source"
	kindSweepJob      = "sweep-job"
	kindEdge          = "edge"
	kindPurge         = "purge"
	kindEpoch         = "epoch"
	kindOperation     = "operation"
	kindRevocation    = "revocation"
	kindRecord        = "record"
	kindPurgeEvidence = "purge-evidence"
	purgeWork         = "purge_work"
	proposalRevision  = "proposal_revision"
	purgeOrigins      = "origins"
	modeSupersede     = "supersede"
	modeConflict      = "conflict"

	oldVersion     = 3
	kindProposal   = "proposal"
	kindAcceptance = "acceptance"
	stateAccepted  = "accepted"
	stateProposed  = "proposed"
	stateRevoked   = "revoked"

	stateSuperseded = "superseded"
	stateConflicted = "conflicted"
	fieldRecordedAt = "recorded_at"
)

type object = map[string]any

type inventory struct {
	scope memy.Scope
	at    time.Time
	docs  map[string]object
	input map[string]*row
	// Counts derived from keys, so large withdrawals stay linear.
	selected map[string]string
	bindings map[string]int
	// Hashed inputs by revision and relation, and the IDs that are still known.
	erasedInputs map[string][]string
	names        map[string]string
	reviews      map[string]uint64
	marked       map[string]bool
	report       summary
}

func schema() (*jsonschema.Schema, error) {
	const id = "https://github.com/skosovsky/memy/schemas/document-v3.schema.json"
	c := jsonschema.NewCompiler()
	c.RegisterFormat(&jsonschema.Format{Name: "memy-identifier", Validate: func(v any) error {
		s, ok := v.(string)
		if !ok {
			return nil
		}
		return (memy.RevisionRef{RecordID: s, Revision: 1}).Validate()
	}})
	c.RegisterFormat(&jsonschema.Format{Name: "memy-digest", Validate: func(v any) error {
		if str, ok := v.(string); ok && !digestPattern.MatchString(str) {
			return memy.ErrSchema
		}
		return nil
	}})
	c.AssertFormat()
	c.AssertContent()
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(contract))
	if err != nil {
		return nil, err
	}
	if err = c.AddResource(id, value); err != nil {
		return nil, err
	}
	return c.Compile(id)
}

func hash(v any) string {
	b, err := (memy.JSONCodec[any]{}).Encode(v)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:])
}

func key(kind, id string) string                { return kind + "/" + hash(id) }
func revision(kind, id string, n uint64) string { return fmt.Sprintf("%s/%020d", key(kind, id), n) }
func text(d object, k string) string            { v, _ := d[k].(string); return v }
func nested(d object, k string) object          { v, _ := d[k].(object); return v }
func number(d object, k string) uint64 {
	v, _ := d[k].(json.Number)
	n, err := v.Int64()
	if err != nil || n < 0 {
		return 0
	}
	return uint64(n)
}
func items(d object, k string) []any { v, _ := d[k].([]any); return v }

func convert(ctx context.Context, a approval, data database) ([]summary, error) {
	validator, err := schema()
	if err != nil {
		return nil, err
	}
	if len(a.Scopes) != len(data) {
		return nil, memy.ErrScopeViolation
	}
	report := make([]summary, 0, len(data))
	for _, s := range a.Scopes {
		group := data[s.Key()]
		if group == nil {
			return nil, memy.ErrScopeViolation
		}
		inv := inventory{
			scope: s,
			at:    a.Reviewed,
			docs:  make(map[string]object),
			input: make(map[string]*row),

			selected:     make(map[string]string),
			bindings:     make(map[string]int),
			erasedInputs: map[string][]string{},
			names:        map[string]string{},
			reviews:      make(map[string]uint64),
			marked:       make(map[string]bool),
			report: summary{
				Generation: 0,
				Dropped:    nil,
				Inventory:  "",
				Scope:      hash(s),
				Receipts:   make(map[string]string),
				Rows:       len(group.values),
			},
		}
		if err = inv.inspect(ctx, group, validator); err != nil {
			return nil, err
		}
		if err = inv.checkLinks(); err != nil {
			return nil, err
		}
		if err = inv.rewrite(group); err != nil {
			return nil, err
		}
		report = append(report, inv.report)
	}
	return report, nil
}

var digestPattern = regexp.MustCompile("^[a-fA-F0-9]{64}$")

var keyPattern = regexp.MustCompile(
	`^(epoch|active_purge|active_sweep|(head|proposal|operation|revocation|acceptance|purge|purge_job|sweep_job)/[0-9a-f]{64}|(record|proposal_revision)/[0-9a-f]{64}/[0-9]{20}|edge/((source|lineage)/[0-9a-f]{64}|record/[0-9a-f]{64}/(source|lineage))/[0-9a-f]{64}/[0-9]{20}|purge_work/[0-9a-f]{64}/((origins|selected|evidence)/[0-9a-f]{64}|queue/[0-9]{20}))$`,
)

func (i *inventory) inspect(ctx context.Context, p *partition, s *jsonschema.Schema) error {
	left := p.generation
	for _, r := range p.values {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !keyPattern.MatchString(r.key) || i.input[r.key] != nil || r.version > left {
			return memy.ErrSchema
		}
		left -= r.version
		i.input[r.key] = r
		if r.data == nil {
			if !canDelete(r.key) {
				return memy.ErrSchema
			}
			continue
		}
		doc, err := (memy.JSONCodec[object]{}).Decode(r.data)
		if err != nil || !integers(doc) || s.Validate(doc) != nil || number(doc, "schema") != oldVersion {
			return memy.ErrSchema
		}
		d := nested(doc, "data")
		if scope, ok := d["scope"]; ok && hash(scope) != hash(i.scope) {
			return memy.ErrScopeViolation
		}
		if err = i.checkKey(r.key, text(doc, "kind"), d); err != nil {
			return err
		}
		i.docs[r.key] = doc
	}
	if left != 0 {
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) get(k string) object { return nested(i.docs[k], "data") }

func (i *inventory) rewrite(p *partition) error {
	h := sha256.New()
	for _, r := range p.values {
		if err := i.rewriteRow(p, r); err != nil {
			return err
		}
		fmt.Fprintf(h, "%s/%d/%s\n", r.key, r.version, hash(r.data))
	}
	i.report.Generation = p.generation
	i.report.Inventory = hex.EncodeToString(h.Sum(nil))
	return nil
}

func (i *inventory) rewriteRow(p *partition, r *row) error {
	doc := i.docs[r.key]
	if doc == nil {
		return nil
	}
	doc["schema"] = memy.SchemaVersion
	changed := i.transition(r.key, doc)
	if changed {
		if p.generation >= uint64(memy.MaxVersion) {
			return memy.ErrConflict
		}
		p.generation++
		r.version++
	}
	if text(doc, "kind") == kindAcceptance {
		i.report.Dropped = append(i.report.Dropped, hash(r.key))
		r.data = nil
	} else {
		b, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		r.data = b
	}

	return nil
}

func (i *inventory) transition(k string, doc object) bool {
	if text(doc, "kind") == kindAcceptance {
		return true
	}
	if text(doc, "kind") != kindProposal {
		return false
	}
	d := nested(doc, "data")
	if !strings.HasPrefix(k, "proposal/") || (text(d, "state") != stateProposed && text(d, "state") != stateAccepted) {
		return false
	}
	previous := text(d, "state")
	d["state"] = stateProposed
	for _, obj := range []object{d, nested(d, "retention")} {
		deadline, err := time.Parse(time.RFC3339Nano, text(obj, "expires_at"))
		if err == nil && !deadline.IsZero() && !i.at.Before(deadline) {
			d["state"] = "expired"
		}
	}
	return previous != text(d, "state")
}

func proposalDigest(d object) string {
	copyData := maps.Clone(d)
	copyData["digest"] = ""
	copyData["state"] = stateProposed
	return hash(copyData)
}

func (i *inventory) proposal(d object) error {
	if text(d, "payload_codec") != "json/v2" || text(d, "reference_codec") != "json/v2" {
		return memy.ErrUnsupported
	}
	valid, err := decodeAs[memy.Interval](nested(d, "valid"))
	if err != nil || valid.Validate() != nil || !validTime(text(d, "created_at")) ||
		!encodedJSON(text(d, "payload")) {
		return memy.ErrSchema
	}
	for _, value := range items(d, "sources") {
		src, _ := value.(object)
		if !encodedJSON(text(src, "reference")) {
			return memy.ErrSchema
		}
	}
	if hash(nested(d, "scope")) != hash(i.scope) || proposalDigest(d) != text(d, "digest") {
		return memy.ErrSchema
	}
	return nil
}

func (i *inventory) checkKey(k, kind string, d object) error {
	id := text(d, "id")
	op := text(d, "operation_id")
	switch kind {
	case kindEpoch:
		if k == kindEpoch {
			return nil
		}
	case kindProposal:
		if k == key(kindProposal, id) || k == revision("proposal_revision", id, number(d, "revision")) {
			return i.proposal(d)
		}
	case kindRecord:
		if k == key("head", id) || k == revision(kindRecord, id, number(d, "revision")) {
			return nil
		}
	case kindAcceptance:
		if k == key(kind, text(d, "proposal_id")) {
			return nil
		}
	case kindOperation:
		if strings.HasPrefix(k, "operation/") {
			return nil
		}
	case "membership":
		if strings.HasPrefix(k, "edge/") {
			return nil
		}
	case kindRevocation:
		sel := nested(d, "selector")
		if k == key(kind, text(sel, "kind")+"/"+text(sel, "id")) {
			return nil
		}
	default:
		return i.maintenanceKey(k, kind, op, d)
	}
	return memy.ErrSchema
}

func (i *inventory) maintenanceKey(k, kind, op string, d object) error {
	switch kind {
	case kindPurge:
		batch := nested(d, "batch")
		if k == key(kind, text(batch, "operation_id")) && hash(nested(batch, "scope")) == hash(i.scope) &&
			text(d, "state") == "complete" &&
			d["canonical_complete"] == true {
			return nil
		}
	case "purge-active", "sweep-active":
		return memy.ErrConflict
	case "purge-job", kindSweepJob:
		if k == key(strings.ReplaceAll(kind, "-", "_"), op) && completedJob(d) &&
			(kind == kindSweepJob || text(d, "after") == "") {
			return nil
		}
	case "purge-item", kindPurgeEvidence:
		if strings.HasPrefix(k, key("purge_work", op)+"/") {
			return nil
		}
	}
	return memy.ErrSchema
}

func canDelete(k string) bool {
	kind, _, _ := strings.Cut(k, "/")
	switch kind {
	case "active_sweep",
		"active_purge",
		kindEdge,
		kindRecord,
		"proposal",
		proposalRevision,
		"acceptance",
		kindRevocation:
		return true
	case purgeWork:
		return strings.Contains(k, "/origins/")
	}
	return false
}

func completedJob(d object) bool {
	return text(d, "phase") == "done" && text(d, "resume") == "" &&
		text(d, "origin") == "" &&
		text(d, "purge_operation") == "" &&
		text(d, "resume_after") == ""
}
