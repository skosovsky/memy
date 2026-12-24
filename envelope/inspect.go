package envelope

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/internal/purgebatch"
)

// inspect checks what RecallProjected guarantees about its result and collects
// each revision once. Its totals also show a result that lost a revision.
func inspect[O, R any](scope memy.Scope, result memy.ProjectedRecallResult[O, R]) ([]memy.RevisionRef, error) {
	size := len(result.Projections) + len(result.Omissions)
	if size == 0 || !validProgress(result.Progress, size) {
		return nil, memy.ErrInvalid
	}
	available, valid := backends(result.Coverage)
	if !valid {
		return nil, memy.ErrInvalid
	}
	lineage := make([]memy.RevisionRef, 0, size)
	seen := make(map[memy.RevisionRef]bool, size)
	add := func(ref memy.RevisionRef) bool {
		if ref.Validate() != nil || seen[ref] {
			return false
		}
		seen[ref] = true
		lineage = append(lineage, ref)
		return true
	}
	for _, p := range result.Projections {
		if p.Scope != scope {
			return nil, memy.ErrScopeViolation
		}
		if !add(memy.RevisionRef{RecordID: p.RecordID, Revision: p.Revision}) || !validProjection(p) ||
			!validEvidence(p.Retrieval, available) {
			return nil, memy.ErrInvalid
		}
	}
	for _, omission := range result.Omissions {
		if !add(omission.Ref) || (omission.Reason != memy.OmittedBudget && omission.Reason != memy.OmittedOversized) {
			return nil, memy.ErrInvalid
		}
	}
	return lineage, nil
}

// validProgress requires every returned candidate to be accounted for. It also
// bounds the number of revisions. The first comparison keeps the sum from wrapping.
func validProgress(p memy.RecallProgress, kept int) bool {
	return p.CanonicalFiltered >= 0 && p.RankingOmitted >= 0 && p.CanonicalChecked == p.ReturnedCandidates &&
		p.ReturnedCandidates <= memy.MaxSearchCandidates &&
		p.CanonicalFiltered <= p.CanonicalChecked &&
		p.CanonicalFiltered+p.RankingOmitted+kept == p.CanonicalChecked
}

// backends returns the backends that could supply evidence.
func backends(coverage []memy.Coverage) (map[string]bool, bool) {
	if len(coverage) == 0 || len(coverage) > memy.MaxSearchBackends {
		return nil, false
	}
	available := make(map[string]bool, len(coverage))
	for _, c := range coverage {
		if _, repeated := available[c.Backend]; repeated || !purgebatch.ValidID(c.Backend) {
			return nil, false
		}
		switch c.Status {
		case "ready", "degraded", "pending", "eventual":
			available[c.Backend] = true
		case "unavailable":
			available[c.Backend] = false
		default:
			return nil, false
		}
	}
	return available, true
}

func validProjection[O, R any](p memy.Projection[O, R]) bool {
	key, err := hex.DecodeString(p.CacheKey)
	return err == nil && len(key) == sha256.Size && p.Trust == "data" &&
		(p.State == memy.Active || p.State == memy.Conflicted) &&
		purgebatch.ValidID(p.AuthorityPolicyVersion) &&
		validProvenance(p.Provenance) && validReconciliation(p.Reconciliation)
}

func validProvenance[R any](p memy.Provenance[R]) bool {
	if len(p.Sources) == 0 || p.Evidence == "" || !purgebatch.ValidID(p.Extractor) {
		return false
	}
	for _, source := range p.Sources {
		if !purgebatch.ValidID(source.ID) || !purgebatch.ValidID(source.Revision) {
			return false
		}
	}
	return validRefs(p.Lineage)
}

func validReconciliation(r *memy.Reconciliation) bool {
	if r == nil || r.Basis == "" || !purgebatch.ValidID(r.PolicyVersion) {
		return false
	}
	switch r.Mode {
	case memy.Append:
		return validRefs(r.Related)
	case memy.Duplicate, memy.Supersede, memy.Conflict:
		return len(r.Related) != 0 && validRefs(r.Related)
	default:
		return false
	}
}

func validRefs(refs []memy.RevisionRef) bool {
	for _, ref := range refs {
		if ref.Validate() != nil {
			return false
		}
	}
	return true
}

func validEvidence(evidence *memy.RetrievalEvidence, available map[string]bool) bool {
	if evidence == nil || evidence.Score.Validate() != nil || len(evidence.Signals) == 0 {
		return false
	}
	seen := make(map[string]bool, len(evidence.Signals))
	for _, signal := range evidence.Signals {
		if !available[signal.Backend] || seen[signal.Backend] || signal.Rank < 1 || signal.Score.Validate() != nil {
			return false
		}
		seen[signal.Backend] = true
	}
	return true
}
