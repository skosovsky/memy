// Package contexty turns a canonical memy recall into one contexty artifact and
// back. The artifact holds the complete JSON body: provenance, retrieval evidence,
// authority policy and omission reasons. Its source references name every revision
// that can revoke it. The model sees only the text that the host makes from the
// checked body, always as data and never as instructions.
//
// Import it under another name when the program also uses
// github.com/skosovsky/contexty.
package contexty

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/skosovsky/contexty"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
)

const (
	// ArtifactType marks artifacts of this package for a shared materialization policy.
	ArtifactType = "memy.recall"
	// KindRevision marks a source reference to a canonical revision. Its Namespace
	// is the scope key, ID the record and CheckpointID the revision.
	KindRevision = "memy.revision"
	// KindSource marks a source reference to a provenance source and its revision.
	KindSource = "memy.source"
	// KindEpoch marks the last reference of a group: all references of one artifact.
	// Its CheckpointID is the scope epoch of the recall, which lets a deletion of the
	// whole scope spare newer copies. The URI of every reference is a checksum of the
	// group, so a lost, moved or changed reference is found on a message too, also
	// after contexty merged the references of several messages. This finds damage and
	// is not a signature.
	KindEpoch = "memy.epoch"
)

// Config leaves representation, identity, permissions and the limit with the host.
type Config[O, R any] struct {
	// Scope is the trusted scope of the session.
	Scope memy.Scope
	// Role is user or tool. Recalled knowledge is never a system instruction.
	Role contexty.Role
	// MaxBytes limits the JSON body and, separately, the text for the model.
	MaxBytes int
	// Represent writes the text for the model from a checked body.
	Represent func(context.Context, memy.ProjectedRecallResult[O, R]) (string, error)
}

// Recalled is a checked body with every revision that can revoke it and the fence
// that the host took before the recall.
type Recalled[O, R any] struct {
	Fence   memy.EpochFence
	Result  memy.ProjectedRecallResult[O, R]
	Lineage []memy.RevisionRef
}

// Bridge builds and reads the artifacts of one scope.
type Bridge[O, R any] struct{ config Config[O, R] }

// New checks the host configuration.
func New[O, R any](config Config[O, R]) (Bridge[O, R], error) {
	if config.Scope.Validate() != nil || config.MaxBytes < 1 || config.Represent == nil ||
		(config.Role != contexty.RoleUser && config.Role != contexty.RoleTool) {
		return Bridge[O, R]{}, memy.ErrInvalid
	}
	return Bridge[O, R]{config: config}, nil
}

// Artifact stores an unchanged RecallProjected result under the ID of the host.
// Take the fence with Engine.Fence before that recall.
//
// The artifact is ephemeral and is not persisted. To store it, set Persistence,
// register the storage as a memy Sink and write in Engine.WithDerivedWrite with the
// same fence and the lineage from Read. A write that lost to Forget is then refused.
func (b Bridge[O, R]) Artifact(
	id string,
	fence memy.EpochFence,
	result memy.ProjectedRecallResult[O, R],
) (contexty.ContextArtifact, error) {
	if id == "" || b.config.Represent == nil {
		return contexty.ContextArtifact{}, memy.ErrInvalid
	}
	if fence.Scope != b.config.Scope {
		return contexty.ContextArtifact{}, memy.ErrScopeViolation
	}
	if fence.Epoch > memy.MaxVersion {
		return contexty.ContextArtifact{}, memy.ErrInvalid
	}
	body, err := envelope.PrepareJSON(b.config.Scope, result, b.config.MaxBytes)
	if err != nil {
		return contexty.ContextArtifact{}, err
	}
	artifact := contexty.NewMemoryBlock(id, contexty.JSONPayload(string(body.Data))).ContextArtifact
	artifact.ArtifactType = ArtifactType
	artifact.Lifecycle = contexty.ArtifactLifecycleEphemeral
	artifact.Persistence = contexty.ArtifactPersistenceSkip
	artifact.SourceRefs = sourceRefs(fence, body.Lineage, result)
	return artifact, nil
}

// Read checks the body against the source references and returns both. A lost,
// added or changed reference, another payload part and a body that is malformed or
// disagrees with the references are ErrSchema. A changed text inside a well-formed
// body is not detected: keeping the stored bytes intact is up to the host.
// A reference to another scope is ErrScopeViolation. Read does not check that the
// revisions are still available: use Engine.WithDerivedWrite with the lineage.
func (b Bridge[O, R]) Read(artifact contexty.ContextArtifact) (Recalled[O, R], error) {
	var none Recalled[O, R]
	if b.config.Represent == nil {
		return none, memy.ErrInvalid
	}
	payload := artifact.Payload
	if artifact.Kind != contexty.ArtifactKindMemoryBlock || artifact.ArtifactType != ArtifactType ||
		artifact.Blob != nil || payload.Text != "" || len(payload.Binary) != 0 || payload.MIMEType != "" ||
		payload.Error != nil || payload.Progress != nil || payload.Control != nil {
		return none, memy.ErrSchema
	}
	lineage, err := b.Lineage(artifact.SourceRefs)
	if err != nil {
		return none, err
	}
	groups, ok := groupsOf(artifact.SourceRefs)
	if !ok || len(groups) != 1 {
		return none, memy.ErrSchema
	}
	fence := groups[0].fence
	result, err := envelope.ValidateJSON[O, R](b.config.Scope, lineage, payload.Data, b.config.MaxBytes)
	if err != nil {
		return none, err
	}
	if !slices.Equal(artifact.SourceRefs, sourceRefs(fence, lineage, result)) {
		return none, memy.ErrSchema
	}
	return Recalled[O, R]{Fence: fence, Result: result, Lineage: lineage}, nil
}

// Materialize is the function for [contexty.ArtifactMaterializationPolicy]. It
// calls Represent only after Read accepts the artifact. If the engine also gets
// other artifacts, choose the function by ArtifactType.
func (b Bridge[O, R]) Materialize(
	ctx context.Context,
	artifact contexty.ContextArtifact,
) (contexty.ArtifactRepresentation, error) {
	var none contexty.ArtifactRepresentation
	if err := ctx.Err(); err != nil {
		return none, err
	}
	recalled, err := b.Read(artifact)
	if err != nil {
		return none, err
	}
	text, err := b.config.Represent(ctx, recalled.Result)
	if err != nil {
		return none, err
	}
	if err = ctx.Err(); err != nil {
		return none, err
	}
	if len(text) > b.config.MaxBytes {
		return none, memy.ErrBudget
	}
	if text == "" || !utf8.ValidString(text) {
		return none, memy.ErrInvalid
	}
	return contexty.ArtifactRepresentation{
		Role: b.config.Role, Parts: []contexty.ContentPart{contexty.TextPart{Text: text}},
	}, nil
}

// DependsOn reports whether a message with these source references falls under a
// purge batch. Add the unchanged SourceRefs of an artifact to every message that
// repeats its text; a message may carry references of several artifacts. The host
// removes the message: Affected covers only artifacts, and neither reaches copies
// that were already delivered elsewhere.
//
// A scope or subject selector covers every copy of the scope from an older epoch,
// even if the batch names no records. A message with damaged references of this
// package falls under every batch: its dependencies cannot be proved.
func (b Bridge[O, R]) DependsOn(refs []contexty.SourceRef, batch memy.PurgeBatch) bool {
	if batch.Scope != b.config.Scope {
		return false
	}
	groups, ok := groupsOf(refs)
	whole := batch.Selector.Kind == memy.SelectScope || batch.Selector.Kind == memy.SelectSubject
	return !ok || slices.ContainsFunc(groups, func(g group) bool {
		// A retired record ID is never used again, so a named record needs no epoch.
		return g.fence.Scope == batch.Scope && (whole && g.fence.Epoch < batch.Epoch ||
			slices.ContainsFunc(g.lineage, func(ref memy.RevisionRef) bool {
				return slices.Contains(batch.Records, ref.RecordID)
			}))
	})
}

// Affected returns the IDs of artifacts that a purge batch must remove, for
// [contexty.DeltaRemoveArtifact]. It also returns every damaged artifact of this
// package, of any scope: its dependencies cannot be proved, and Read refuses it
// anyway. An artifact is recognized by ArtifactType or by the kind of a source
// reference. If a copy lost both, only the host can tell where it came from.
func (b Bridge[O, R]) Affected(artifacts []contexty.ContextArtifact, batch memy.PurgeBatch) ([]string, error) {
	if b.config.Represent == nil {
		return nil, memy.ErrInvalid
	}
	if batch.Scope != b.config.Scope {
		return nil, memy.ErrScopeViolation
	}
	var ids []string
	for _, artifact := range artifacts {
		ours := artifact.ArtifactType == ArtifactType || slices.ContainsFunc(artifact.SourceRefs, own)
		if ours && (b.DependsOn(artifact.SourceRefs, batch) || !provable(artifact)) {
			ids = append(ids, artifact.ID)
		}
	}
	return ids, nil
}

// Lineage returns the distinct revisions behind copies with these references, such
// as stored messages. References of other kinds belong to the host and are skipped.
// A damaged group is ErrSchema. A reference of this package to another scope is
// ErrScopeViolation, because WithDerivedWrite protects one scope at a time.
//
// Check the result with Engine.WithDerivedWrite before the copies are written or
// used again, and a refusal with Stale. An empty result means that they depend on no memy record, so there is
// nothing to check, and WithDerivedWrite refuses an empty lineage.
func (b Bridge[O, R]) Lineage(refs []contexty.SourceRef) ([]memy.RevisionRef, error) {
	namespace := b.config.Scope.Key()
	if slices.ContainsFunc(refs, func(ref contexty.SourceRef) bool { return own(ref) && ref.Namespace != namespace }) {
		return nil, memy.ErrScopeViolation
	}
	groups, ok := groupsOf(refs)
	if !ok {
		return nil, memy.ErrSchema
	}
	lineage := make([]memy.RevisionRef, 0, len(refs))
	for _, g := range groups {
		for _, ref := range g.lineage {
			if !slices.Contains(lineage, ref) {
				lineage = append(lineage, ref)
			}
		}
	}
	return lineage, nil
}

// Stale reports whether an error of Engine.WithDerivedWrite proves that a copy is
// stale: a revision or its source is replaced, expired, deleted or withdrawn. The
// engine joins its verdict with the cause, so ErrStaleInput alone proves nothing: a
// failed read, a canceled call or maintenance of the scope returns it too.
//
// Sources.Validate of the host must keep the two apart: a missing or changed source
// is ErrSourceUnavailable, ErrStaleInput, ErrRevoked or ErrNotFound, an outage is
// an error that wraps none of these four. Otherwise it removes current copies.
//
// The verdict counts only if Engine.Fence returns the same fence after the check. A
// deletion in between refuses current copies as well.
func Stale(err error) bool {
	//nolint:errorlint // the tree is walked to look at every cause, not at the first match
	switch wrapped := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		causes := wrapped.Unwrap()
		return len(causes) != 0 && !slices.ContainsFunc(causes, func(cause error) bool { return !Stale(cause) })
	case interface{ Unwrap() error }:
		return Stale(wrapped.Unwrap())
	}
	return errors.Is(err, memy.ErrStaleInput) || errors.Is(err, memy.ErrRevoked) ||
		errors.Is(err, memy.ErrNotFound) || errors.Is(err, memy.ErrSourceUnavailable)
}

// group is the references of one artifact.
type group struct {
	fence   memy.EpochFence
	lineage []memy.RevisionRef
}

// groupsOf collects references by the checksum in their URI and reports whether
// every group is complete. A repeated reference adds nothing: contexty drops
// repetitions when it merges messages, and a host may concatenate them.
func groupsOf(refs []contexty.SourceRef) ([]group, bool) {
	var order []string
	members := make(map[string][]contexty.SourceRef)
	for _, ref := range refs {
		if !own(ref) || slices.Contains(members[ref.URI], ref) {
			continue
		}
		if len(members[ref.URI]) == 0 {
			order = append(order, ref.URI)
		}
		members[ref.URI] = append(members[ref.URI], ref)
	}
	groups := make([]group, 0, len(order))
	for _, checksum := range order {
		complete, ok := groupOf(members[checksum])
		if !ok {
			return nil, false
		}
		groups = append(groups, complete)
	}
	return groups, true
}

func groupOf(refs []contexty.SourceRef) (group, bool) {
	dependencies, last := refs[:len(refs)-1], refs[len(refs)-1]
	var scope memy.Scope
	err := json.Unmarshal([]byte(last.Namespace), &scope)
	epoch, ok := version(last.CheckpointID)
	fence := memy.EpochFence{Scope: scope, Epoch: epoch}
	if err != nil || !ok || scope.Validate() != nil || !slices.Equal(refs, seal(fence, dependencies)) {
		return group{}, false
	}
	lineage := make([]memy.RevisionRef, 0, len(dependencies))
	for _, ref := range dependencies {
		if ref.Kind != KindRevision {
			continue
		}
		revision, valid := version(ref.CheckpointID)
		exact := memy.RevisionRef{RecordID: ref.ID, Revision: revision}
		if !valid || exact.Validate() != nil {
			return group{}, false
		}
		lineage = append(lineage, exact)
	}
	// Every artifact depends on at least one revision.
	return group{fence: fence, lineage: lineage}, len(lineage) > 0
}

// version reads a number exactly as this package writes it, within the limit of memy.
func version(text string) (memy.Version, bool) {
	number, err := strconv.ParseUint(text, 10, 64)
	return memy.Version(number), err == nil && memy.Version(number) <= memy.MaxVersion &&
		strconv.FormatUint(number, 10) == text
}

// own reports whether this package wrote the reference.
func own(ref contexty.SourceRef) bool {
	return ref.Kind == KindRevision || ref.Kind == KindSource || ref.Kind == KindEpoch
}

// provable reports whether the artifact is complete for the scope that its own
// references name. It does not depend on the host types or limit, so an artifact of
// another bridge is not taken for a damaged one.
func provable(artifact contexty.ContextArtifact) bool {
	groups, ok := groupsOf(artifact.SourceRefs)
	if !ok || len(groups) == 0 {
		return false
	}
	reader, err := New(Config[json.RawMessage, json.RawMessage]{
		Scope: groups[0].fence.Scope, Role: contexty.RoleUser, MaxBytes: max(1, len(artifact.Payload.Data)),
		Represent: func(context.Context, memy.ProjectedRecallResult[json.RawMessage, json.RawMessage]) (string, error) {
			return "", memy.ErrUnsupported
		},
	})
	if err != nil {
		return false
	}
	_, err = reader.Read(artifact)
	return err == nil
}

// sourceRefs lists revisions in lineage order, then the distinct sources and the epoch.
func sourceRefs[O, R any](
	fence memy.EpochFence,
	lineage []memy.RevisionRef,
	result memy.ProjectedRecallResult[O, R],
) []contexty.SourceRef {
	namespace := fence.Scope.Key()
	refs := make([]contexty.SourceRef, 0, len(lineage)+len(result.Projections)+1)
	for _, ref := range lineage {
		refs = append(refs, contexty.SourceRef{
			Namespace: namespace, Kind: KindRevision, ID: ref.RecordID,
			CheckpointID: strconv.FormatUint(uint64(ref.Revision), 10), URI: "",
		})
	}
	seen := make(map[contexty.SourceRef]bool)
	for _, projection := range result.Projections {
		for _, source := range projection.Provenance.Sources {
			ref := contexty.SourceRef{
				Namespace: namespace, Kind: KindSource, ID: source.ID, CheckpointID: source.Revision, URI: "",
			}
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	return seal(fence, refs)
}

// seal returns a complete group: the dependencies and KindEpoch, all marked with
// their common checksum.
func seal(fence memy.EpochFence, dependencies []contexty.SourceRef) []contexty.SourceRef {
	refs := append(slices.Clone(dependencies), contexty.SourceRef{
		Namespace: fence.Scope.Key(), Kind: KindEpoch, ID: "",
		CheckpointID: strconv.FormatUint(uint64(fence.Epoch), 10), URI: "",
	})
	sum := sha256.New()
	for _, ref := range refs {
		for _, part := range []string{ref.Namespace, ref.Kind, ref.ID, ref.CheckpointID} {
			// The length keeps neighbouring values apart.
			_, _ = fmt.Fprintf(sum, "%d:%s", len(part), part)
		}
	}
	checksum := "sha256:" + hex.EncodeToString(sum.Sum(nil))
	for i := range refs {
		refs[i].URI = checksum
	}
	return refs
}
