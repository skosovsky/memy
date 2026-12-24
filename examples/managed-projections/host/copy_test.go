package host_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/envelope"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/examples/managed-projections/host"
	"github.com/skosovsky/memy/reference"
)

// smallBody fits one short record with the omissions of the others.
const smallBody = 1400

// commit stores a revision with its own source, so one source can be withdrawn.
func commit(t *testing.T, s *host.Session, sc memy.Scope, id, value string, expected memy.Version) memy.RevisionRef {
	t.Helper()
	return commitFrom(t, s, sc, id, value, expected, nil,
		memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolver", Basis: "reviewed"})
}

func commitFrom(
	t *testing.T, s *host.Session, sc memy.Scope, id, value string, expected memy.Version,
	lineage []memy.RevisionRef, reconcile memy.Reconciliation,
) memy.RevisionRef {
	t.Helper()
	source := memy.Source[string]{ID: "source-" + id, Revision: "current", Reference: "host://" + id}
	if err := errors.Join(s.Provision(sc), s.Sources.Put(sc, source)); err != nil {
		t.Fatal(err)
	}
	operation := id + "-" + value[:1]
	p, err := s.Engine.Remember(t.Context(), "writer", sc, "remember-"+operation, host.Purpose,
		memy.Suggestion[string, string]{
			Payload: value, Sources: []memy.Source[string]{source}, Evidence: "input", Extractor: "host",
			ObservedAt: s.Clock.Now(), Lineage: lineage,
		})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := s.Engine.Accept(t.Context(), "reviewer", sc, p.ID, p.Digest, p.Revision, host.Purpose)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := s.Engine.Commit(t.Context(), "reviewer", sc, host.Purpose, memy.CommitRequest{
		OperationID: "commit-" + operation, ProposalID: p.ID, Acceptance: accepted, RecordID: id, Expected: expected,
		Reconcile: reconcile,
	})
	if err != nil {
		t.Fatal(err)
	}
	return memy.RevisionRef{RecordID: receipt.RecordID, Revision: receipt.Revision}
}

// withdrawB revokes the source of record b and nothing else.
func withdrawB(t *testing.T, s *host.Session, sc memy.Scope) memy.PurgeReceipt {
	t.Helper()
	receipt, err := s.Engine.Forget(t.Context(), "reader", sc, host.Purpose, memy.ForgetRequest{
		OperationID: "withdraw-b", Selector: memy.Selector{Kind: memy.SelectSource, ID: "source-b"},
		Reason: "withdrawn", PolicyVersion: "delete", Limit: 256, MaxBytes: 64 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

// packed recalls the records within a small body and checks what was kept.
func packed(
	t *testing.T, s *host.Session, sc memy.Scope, selected int, refs ...memy.RevisionRef,
) (memy.EpochFence, host.Result) {
	t.Helper()
	fence, result, err := s.Prepare(t.Context(), sc, refs, smallBody)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Projections) != selected || len(result.Omissions) != len(refs)-selected {
		t.Fatalf("projections=%d omissions=%+v", len(result.Projections), result.Omissions)
	}
	return fence, result
}

// stored counts artifacts and links in the checkpoint file itself.
func stored(t *testing.T, dir string) [2]int {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "checkpoints.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var count [2]int
	const query = "SELECT (SELECT count(*) FROM artifacts),(SELECT count(*) FROM lineage)"
	if err = db.QueryRowContext(t.Context(), query).Scan(&count[0], &count[1]); err != nil {
		t.Fatal(err)
	}
	return count
}

func reopen(t *testing.T, s *host.Session, dir string, sc memy.Scope) *host.Session {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next := openSession(t, dir)
	if err := next.Provision(sc); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c"} {
		source := memy.Source[string]{ID: "source-" + id, Revision: "current", Reference: "host://" + id}
		if err := next.Sources.Put(sc, source); err != nil {
			t.Fatal(err)
		}
	}
	return next
}

// omittedCopy is a stored body that names b only as an omission.
type omittedCopy struct {
	dir    string
	scope  memy.Scope
	refs   []memy.RevisionRef
	key    string
	backup checkpoint.Artifact
}

func storeOmitted(t *testing.T, selected int) (*host.Session, omittedCopy) {
	t.Helper()
	c := omittedCopy{dir: t.TempDir(), scope: scope()}
	s := openSession(t, c.dir)
	c.refs = []memy.RevisionRef{
		commit(t, s, c.scope, "a", "short", 0),
		commit(t, s, c.scope, "b", strings.Repeat("large ", smallBody), 0),
	}
	fence, result := packed(t, s, c.scope, selected, c.refs[1-selected:]...)
	body, err := envelope.PrepareJSON(c.scope, result, host.MaxBodyBytes)
	if err != nil {
		t.Fatal(err)
	}
	if c.key, err = s.Persist(t.Context(), fence, "copy", result); err != nil {
		t.Fatal(err)
	}
	if c.backup, err = s.Checkpoints.Load(t.Context(), c.scope, c.key); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(t.Context(), c.scope, c.key)
	if err != nil || !bytes.Equal(got.Data, body.Data) || stored(t, c.dir) != [2]int{1, selected + 1} {
		t.Fatalf("read=%s stored=%v err=%v", got.Data, stored(t, c.dir), err)
	}
	return s, c
}

func refused(t *testing.T, s *host.Session, sc memy.Scope, key string) {
	t.Helper()
	got, err := s.Read(t.Context(), sc, key)
	if err == nil || got.Data != nil || len(got.Value.Omissions) != 0 {
		t.Fatalf("served %q err=%v", got.Data, err)
	}
}

func TestWithdrawnSourceOfOmittedRecordRemovesCopy(t *testing.T) {
	for name, selected := range map[string]int{"with selection": 1, "omissions only": 0} {
		t.Run(name, func(t *testing.T) {
			// Arrange: b never fits, so its text is not in the stored body.
			s, c := storeOmitted(t, selected)
			s.Checkpoints.FailPurge(errors.New("offline"))
			// Act: the sink is offline while only the source of b is withdrawn.
			pending := withdrawB(t, s, c.scope)
			// Assert: old bytes are not returned, not even after a restart.
			refused(t, s, c.scope, c.key)
			s = reopen(t, s, c.dir, c.scope)
			refused(t, s, c.scope, c.key)
			// Act: the same operation completes and removes the copy with its links.
			complete := withdrawB(t, s, c.scope)
			// Assert.
			if pending.State == memy.PurgeComplete || complete.State != memy.PurgeComplete ||
				stored(t, c.dir) != [2]int{} {
				t.Fatalf("pending=%+v complete=%+v stored=%v", pending, complete, stored(t, c.dir))
			}
			restoreRevoked(t, s, c, complete.Batch.Epoch)
			// The independent record a can be stored and read again.
			key, _, _ := persist(t, s, c.scope, "fresh", c.refs...)
			fresh, err := s.Read(t.Context(), c.scope, key)
			if err != nil || len(fresh.Value.Projections) != 1 || fresh.Value.Projections[0].Output != "short" {
				t.Fatalf("fresh=%+v err=%v", fresh.Value, err)
			}
		})
	}
}

// restoreRevoked puts a backup of the revoked copy back. It is refused and deleted again.
func restoreRevoked(t *testing.T, s *host.Session, c omittedCopy, epoch memy.Version) {
	t.Helper()
	if _, err := s.Checkpoints.Put(
		t.Context(),
		memy.EpochFence{Scope: c.scope},
		c.backup,
	); !errors.Is(
		err,
		memy.ErrStaleInput,
	) {
		t.Fatalf("old write epoch err=%v", err)
	}
	key, err := s.Checkpoints.Put(t.Context(), memy.EpochFence{Scope: c.scope, Epoch: epoch}, c.backup)
	if err != nil {
		t.Fatal(err)
	}
	refused(t, s, c.scope, key)
	if stored(t, c.dir) != [2]int{} {
		t.Fatalf("stored=%v", stored(t, c.dir))
	}
}

func TestRevokedOmissionStopsPausedPersist(t *testing.T) {
	for name, selected := range map[string]int{"with selection": 1, "omissions only": 0} {
		t.Run(name, func(t *testing.T) {
			// Arrange: the host prepared the body and paused before storing it.
			dir, sc := t.TempDir(), scope()
			s := openSession(t, dir)
			a := commit(t, s, sc, "a", "short", 0)
			b := commit(t, s, sc, "b", strings.Repeat("large ", smallBody), 0)
			fence, result := packed(t, s, sc, selected, []memy.RevisionRef{a, b}[1-selected:]...)
			resume, done := make(chan struct{}), make(chan error, 1)
			go func() {
				<-resume
				_, err := s.Persist(context.Background(), fence, "late", result)
				done <- err
			}()
			// Act.
			receipt := withdrawB(t, s, sc)
			close(resume)
			err := <-done
			// Assert.
			if receipt.State != memy.PurgeComplete || !errors.Is(err, memy.ErrStaleInput) ||
				stored(t, dir) != [2]int{} {
				t.Fatalf("receipt=%+v stored=%v err=%v", receipt, stored(t, dir), err)
			}
		})
	}
}

func TestReplacedOmissionRemovesCopyOnRead(t *testing.T) {
	// Arrange.
	s, c := storeOmitted(t, 1)
	s.Clock.Advance(time.Hour)
	// Act.
	next := commit(t, s, c.scope, "b", "new", c.refs[1].Revision)
	// Assert.
	refused(t, s, c.scope, c.key)
	if next.Revision != 2 || stored(t, c.dir) != [2]int{} {
		t.Fatalf("next=%v stored=%v", next, stored(t, c.dir))
	}
}

func TestReplacedRevisionCannotBeStored(t *testing.T) {
	// Arrange: a historical recall still returns the first revision.
	dir, sc := t.TempDir(), scope()
	s := openSession(t, dir)
	old := commit(t, s, sc, "a", "old", 0)
	asOf := s.Clock.Now()
	s.Clock.Advance(time.Hour)
	current := commit(t, s, sc, "a", "new", old.Revision)
	fence, err := s.Engine.Fence(t.Context(), "reader", sc, host.Purpose)
	if err != nil {
		t.Fatal(err)
	}
	result, err := memy.RecallProjected(t.Context(), s.Engine, "reader", sc, host.Query{Refs: []memy.RevisionRef{old}},
		host.Search{}, memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: host.Purpose, RecordedAsOf: asOf},
			Search: memy.SearchOptions{MaxCandidates: 1}, Limit: 1,
		},
		reference.ProjectorFunc[string, string, string]{
			PolicyVersion: "history",
			Apply:         func(ctx context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, ctx.Err() },
		}, nil)
	if err != nil || current.Revision != 2 || len(result.Projections) != 1 || result.Projections[0].Output != "old" {
		t.Fatalf("current=%v result=%+v err=%v", current, result, err)
	}
	// Act.
	_, err = s.Persist(t.Context(), fence, "history", result)
	// Assert.
	if !errors.Is(err, memy.ErrStaleInput) || stored(t, dir) != [2]int{} {
		t.Fatalf("stored=%v err=%v", stored(t, dir), err)
	}
}

func TestChangedCopyIsWithheldAndDeleted(t *testing.T) {
	const omission = `{"ref":{"record_id":"b","revision":1},"reason":"oversized"}`
	for name, edit := range map[string]func(*checkpoint.Artifact){
		"lineage of selections only": func(a *checkpoint.Artifact) { a.Lineage = a.Lineage[:1] },
		"extra dependency": func(a *checkpoint.Artifact) {
			a.Lineage = append(a.Lineage, memy.RevisionRef{RecordID: "c", Revision: 1})
		},
		"lost omission":     func(a *checkpoint.Artifact) { a.Data = bytes.Replace(a.Data, []byte(omission), nil, 1) },
		"repeated omission": func(a *checkpoint.Artifact) { a.Data = replace(a.Data, omission, omission+","+omission) },
		"changed reason":    func(a *checkpoint.Artifact) { a.Data = replace(a.Data, `"oversized"`, `"other"`) },
		"changed scope":     func(a *checkpoint.Artifact) { a.Data = replace(a.Data, `"tenant":"a"`, `"tenant":"x"`) },
		"broken JSON":       func(a *checkpoint.Artifact) { a.Data = a.Data[:len(a.Data)-1] },
		"over the limit": func(a *checkpoint.Artifact) {
			a.Data = append(a.Data, bytes.Repeat([]byte(" "), host.MaxBodyBytes)...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange: every referenced record is current, so only the copy is wrong.
			dir, sc := t.TempDir(), scope()
			s := openSession(t, dir)
			a := commit(t, s, sc, "a", "short", 0)
			b := commit(t, s, sc, "b", strings.Repeat("large ", smallBody), 0)
			commit(t, s, sc, "c", "extra", 0)
			fence, result := packed(t, s, sc, 1, a, b)
			body, err := envelope.PrepareJSON(sc, result, host.MaxBodyBytes)
			if err != nil {
				t.Fatal(err)
			}
			artifact := checkpoint.Artifact{Scope: sc, Handle: "changed", Lineage: body.Lineage, Data: body.Data}
			edit(&artifact)
			if bytes.Equal(artifact.Data, body.Data) && slices.Equal(artifact.Lineage, body.Lineage) {
				t.Fatal("edit does not apply")
			}
			key, err := s.Checkpoints.Put(t.Context(), fence, artifact)
			if err != nil {
				t.Fatal(err)
			}
			// Act.
			got, err := s.Read(t.Context(), sc, key)
			// Assert.
			want := map[string]error{"changed scope": memy.ErrScopeViolation, "over the limit": memy.ErrBudget}[name]
			if want == nil {
				want = memy.ErrSchema
			}
			if !errors.Is(err, want) || got.Data != nil || len(got.Value.Projections) != 0 ||
				stored(t, dir) != [2]int{} {
				t.Fatalf("got=%+v stored=%v err=%v", got, stored(t, dir), err)
			}
		})
	}
}

func replace(data []byte, from, to string) []byte {
	return bytes.Replace(data, []byte(from), []byte(to), 1)
}

// movedReader returns an artifact of another scope for the requested key.
type movedReader struct {
	*checkpoint.Store

	artifact checkpoint.Artifact
}

func (r movedReader) Load(context.Context, memy.Scope, string) (checkpoint.Artifact, error) {
	return r.artifact, nil
}

// Omissions carry no scope. Only the key separates equal IDs of two scopes.
func TestOmissionsOfAnotherScopeAreNotDelivered(t *testing.T) {
	// Arrange.
	s, first, second := openSession(t, t.TempDir()), scope(), scope()
	second.Subject = "other"
	var keys [2]string
	var artifacts [2]checkpoint.Artifact
	for i, sc := range []memy.Scope{first, second} {
		b := commit(t, s, sc, "b", strings.Repeat("large ", smallBody), 0)
		fence, result := packed(t, s, sc, 0, b)
		key, err := s.Persist(t.Context(), fence, "copy", result)
		if err != nil {
			t.Fatal(err)
		}
		artifact, err := s.Checkpoints.Load(t.Context(), sc, key)
		if err != nil {
			t.Fatal(err)
		}
		keys[i], artifacts[i] = key, artifact
	}
	if !bytes.Equal(artifacts[0].Data, artifacts[1].Data) || keys[0] == keys[1] {
		t.Fatalf("bodies of equal IDs must match and keys differ: %v", keys)
	}
	read := func(artifact checkpoint.Artifact, key string) error {
		got, err := checkpoint.ReadValidated(t.Context(), movedReader{Store: s.Checkpoints, artifact: artifact},
			s.Engine, "reader", second, host.Purpose, key, host.Decode)
		if err != nil && got.Data != nil {
			t.Fatalf("data with error: %s", got.Data)
		}
		return err
	}
	relabeled := artifacts[0]
	relabeled.Scope = second
	// Act.
	movedErr := read(artifacts[0], keys[1])
	foreignKeyErr := read(artifacts[0], keys[0])
	_, foreignErr := s.Read(t.Context(), second, keys[0])
	relabeledErr := read(relabeled, keys[1])
	withdrawB(t, s, second)
	revokedErr := read(relabeled, keys[1])
	_, firstErr := s.Read(t.Context(), first, keys[0])
	// Assert: a relabeled copy equals the scope's own copy and obeys its revocation.
	if !errors.Is(movedErr, memy.ErrSchema) || !errors.Is(foreignKeyErr, memy.ErrSchema) ||
		!errors.Is(foreignErr, memy.ErrNotFound) {
		t.Fatalf("moved=%v foreign key=%v foreign=%v", movedErr, foreignKeyErr, foreignErr)
	}
	if relabeledErr != nil || revokedErr == nil || firstErr != nil {
		t.Fatalf("relabeled=%v revoked=%v first=%v", relabeledErr, revokedErr, firstErr)
	}
}

type failingReader struct {
	*checkpoint.Store

	loads int
	fault error
}

func (r *failingReader) Load(ctx context.Context, sc memy.Scope, key string) (checkpoint.Artifact, error) {
	r.loads++
	return r.Store.Load(ctx, sc, key)
}
func (r *failingReader) Invalidate(context.Context, memy.Scope, string) error { return r.fault }

func TestReadValidatedUsesOneChosenDecoder(t *testing.T) {
	// Arrange.
	s, sc := openSession(t, t.TempDir()), scope()
	key, _, _ := persist(t, s, sc, "copy", seed(t, s, sc, "a"))
	reader := &failingReader{Store: s.Checkpoints, fault: errors.New("delete failed")}
	calls := 0
	read := func(decode checkpoint.Decoder[string]) (checkpoint.Delivery[string], error) {
		return checkpoint.ReadValidated(t.Context(), reader, s.Engine, "reader", sc, host.Purpose, key, decode)
	}
	// Act.
	_, missingErr := read(nil)
	loadsWithoutDecoder := reader.loads
	changed, changedErr := read(func(_ memy.Scope, lineage []memy.RevisionRef, data []byte) (string, error) {
		clear(data)
		clear(lineage)
		return "value", nil
	})
	refused, refusedErr := read(func(memy.Scope, []memy.RevisionRef, []byte) (string, error) {
		calls++
		return "partial", memy.ErrSchema
	})
	// Assert.
	if !errors.Is(missingErr, memy.ErrInvalid) || loadsWithoutDecoder != 0 {
		t.Fatalf("loads=%d err=%v", loadsWithoutDecoder, missingErr)
	}
	if changedErr != nil || changed.Value != "value" || !bytes.HasPrefix(changed.Data, []byte(`{"projections"`)) {
		t.Fatalf("changed=%+v err=%v", changed, changedErr)
	}
	if calls != 1 || !errors.Is(refusedErr, memy.ErrSchema) || !errors.Is(refusedErr, reader.fault) ||
		refused.Data != nil || refused.Value != "" {
		t.Fatalf("calls=%d refused=%+v err=%v", calls, refused, refusedErr)
	}
}

func TestReadValidatedRefusesEmptyBytes(t *testing.T) {
	// Arrange: a reader loses the bytes and the decoder would accept anything.
	s, sc := openSession(t, t.TempDir()), scope()
	key, _, _ := persist(t, s, sc, "copy", seed(t, s, sc, "a"))
	artifact, err := s.Checkpoints.Load(t.Context(), sc, key)
	if err != nil {
		t.Fatal(err)
	}
	artifact.Data = nil
	accept := func(memy.Scope, []memy.RevisionRef, []byte) (string, error) { return "value", nil }
	// Act.
	got, err := checkpoint.ReadValidated(t.Context(), movedReader{Store: s.Checkpoints, artifact: artifact},
		s.Engine, "reader", sc, host.Purpose, key, accept)
	// Assert.
	if !errors.Is(err, memy.ErrSchema) || got.Value != "" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

// Missing rights say nothing about the copy, so it is withheld but kept.
func TestDeniedReaderDoesNotDeleteCopy(t *testing.T) {
	// Arrange.
	s, sc := openSession(t, t.TempDir()), scope()
	key, _, _ := persist(t, s, sc, "copy", seed(t, s, sc, "a"))
	// Act.
	denied, err := checkpoint.ReadValidated(
		t.Context(), s.Checkpoints, s.Engine, "stranger", sc, host.Purpose, key, host.Decode)
	kept, keptErr := s.Read(t.Context(), sc, key)
	// Assert.
	if !errors.Is(err, memy.ErrUnauthorized) || denied.Data != nil || keptErr != nil || len(kept.Data) == 0 {
		t.Fatalf("denied=%+v err=%v kept err=%v", denied, err, keptErr)
	}
}

// A copy whose key no longer matches its stored links proves nothing and is deleted.
func TestCopyWithBrokenLinksIsDeleted(t *testing.T) {
	for name, direct := range map[string]bool{"found by the store": false, "found by delivery": true} {
		t.Run(name, func(t *testing.T) {
			// Arrange: the omitted record loses its link, the bytes stay valid.
			s, c := storeOmitted(t, 1)
			var reader checkpoint.Reader = s.Checkpoints
			if direct {
				lost := c.backup
				lost.Lineage = lost.Lineage[:1]
				reader = movedReader{Store: s.Checkpoints, artifact: lost}
			} else {
				damage(t, c.dir, "DELETE FROM lineage WHERE record='b'")
			}
			calls := 0
			accept := func(memy.Scope, []memy.RevisionRef, []byte) (string, error) {
				calls++
				return "value", nil
			}
			// Act.
			got, err := checkpoint.ReadValidated(
				t.Context(), reader, s.Engine, "reader", c.scope, host.Purpose, c.key, accept)
			// Assert.
			if !errors.Is(err, memy.ErrSchema) || got.Data != nil || got.Value != "" || calls != 0 ||
				stored(t, c.dir) != [2]int{} {
				t.Fatalf("got=%+v err=%v calls=%d stored=%v", got, err, calls, stored(t, c.dir))
			}
		})
	}
}

// damage changes the checkpoint file behind the store.
func damage(t *testing.T, dir, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "checkpoints.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}

func TestDamagedRowsAreDeletedLocallyAndRemotely(t *testing.T) {
	for name, statement := range map[string]string{
		"lost link":         "DELETE FROM lineage WHERE record='b'",
		"negative revision": "UPDATE lineage SET revision=-1 WHERE record='b'",
		"text revision":     "UPDATE lineage SET revision='x' WHERE record='b'",
		"text epoch":        "UPDATE artifacts SET epoch='x'",
		"negative epoch":    "UPDATE artifacts SET epoch=-1",
		"future epoch":      "UPDATE artifacts SET epoch=1000000",
		"unknown epoch":     "DELETE FROM epochs",
		"binary record":     "UPDATE lineage SET record=CAST(record AS BLOB) WHERE record='b'",
	} {
		for _, remote := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " remote=", remote), func(t *testing.T) {
				// Arrange.
				s, c := storeOmitted(t, 1)
				var reader checkpoint.Reader = s.Checkpoints
				if remote {
					server := httptest.NewServer(checkpoint.Handler(s.Checkpoints, "test"))
					t.Cleanup(server.Close)
					reader = checkpoint.Remote{
						Endpoint: server.URL, Token: "test", Identity: "remote", Client: server.Client(),
					}
				}
				damage(t, c.dir, statement)
				// Act.
				got, err := checkpoint.ReadValidated(
					t.Context(), reader, s.Engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
				// Assert.
				if !errors.Is(err, memy.ErrSchema) || got.Data != nil || stored(t, c.dir) != [2]int{} {
					t.Fatalf("got=%+v err=%v stored=%v", got, err, stored(t, c.dir))
				}
			})
		}
	}
}

// A repeated Put reports success, so the copy must again be reachable by Forget.
func TestRepeatedPutRepairsCopy(t *testing.T) {
	for name, statement := range map[string]string{
		"lost link":        "DELETE FROM lineage WHERE record='b'",
		"binary link":      "UPDATE lineage SET record=CAST(record AS BLOB) WHERE record='b'",
		"text epoch":       "UPDATE artifacts SET epoch='x'",
		"future epoch":     "UPDATE artifacts SET epoch=1000000",
		"wrong handle":     "UPDATE artifacts SET handle='other'",
		"links without it": "DELETE FROM artifacts", // foreign keys are off in this connection
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			damage(t, c.dir, statement)
			// Act.
			key, putErr := s.Checkpoints.Put(t.Context(), memy.EpochFence{Scope: c.scope}, c.backup)
			got, readErr := s.Read(t.Context(), c.scope, key)
			links := stored(t, c.dir)
			receipt := withdrawB(t, s, c.scope)
			// Assert.
			if putErr != nil || key != c.key || readErr != nil || !bytes.Equal(got.Data, c.backup.Data) ||
				links != [2]int{1, 2} {
				t.Fatalf("put=%v read=%v links=%v", putErr, readErr, links)
			}
			if receipt.State != memy.PurgeComplete || stored(t, c.dir) != [2]int{} {
				t.Fatalf("receipt=%+v stored=%v", receipt, stored(t, c.dir))
			}
		})
	}
}

// A wrong epoch must not hide a revoked copy that nobody reads again.
func TestForgetRemovesCopyWithInvalidEpoch(t *testing.T) {
	for _, epoch := range []string{"'x'", "1", "2", "1000000", "-1"} {
		t.Run(epoch, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			damage(t, c.dir, "UPDATE artifacts SET epoch="+epoch)
			// Act.
			receipt := withdrawB(t, s, c.scope)
			// Assert.
			if receipt.State != memy.PurgeComplete || stored(t, c.dir) != [2]int{} {
				t.Fatalf("receipt=%+v stored=%v", receipt, stored(t, c.dir))
			}
		})
	}
}

// Raising the scope epoch must not turn a wrong copy epoch into a valid one.
func TestRaisedScopeEpochDoesNotHideInvalidCopy(t *testing.T) {
	prepare := func(t *testing.T) (*host.Session, string, memy.Scope, []checkpoint.Artifact) {
		t.Helper()
		dir, sc := t.TempDir(), scope()
		s := openSession(t, dir)
		root := commit(t, s, sc, "b", "root", 0)
		var copies []checkpoint.Artifact
		for i := range 5 {
			id := fmt.Sprint("derived", i)
			ref := commitFrom(t, s, sc, id, "value", 0, []memy.RevisionRef{root},
				memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolver", Basis: "reviewed"})
			key, _, _ := persist(t, s, sc, id, ref)
			artifact, err := s.Checkpoints.Load(t.Context(), sc, key)
			if err != nil {
				t.Fatal(err)
			}
			copies = append(copies, artifact)
		}
		damage(t, dir, "UPDATE artifacts SET epoch=1")
		return s, dir, sc, copies
	}
	t.Run("forget in several chunks", func(t *testing.T) {
		// Arrange.
		s, dir, sc, _ := prepare(t)
		var receipt memy.PurgeReceipt
		// Act.
		for range 100 {
			var err error
			receipt, err = s.Engine.Forget(t.Context(), "reader", sc, host.Purpose, memy.ForgetRequest{
				OperationID: "withdraw-b", Selector: memy.Selector{Kind: memy.SelectSource, ID: "source-b"},
				Reason: "withdrawn", PolicyVersion: "delete", Limit: 3, MaxBytes: 64 << 20,
			})
			if err != nil && !errors.Is(err, memy.ErrMaintenance) {
				t.Fatal(err)
			}
			if receipt.State == memy.PurgeComplete {
				break
			}
		}
		// Assert.
		if receipt.State != memy.PurgeComplete || stored(t, dir) != [2]int{} {
			t.Fatalf("receipt=%+v stored=%v", receipt, stored(t, dir))
		}
	})
	t.Run("another copy is stored first", func(t *testing.T) {
		// Arrange.
		s, dir, sc, copies := prepare(t)
		// Act: the write brings the new epoch before the purge.
		_, putErr := s.Checkpoints.Put(t.Context(), memy.EpochFence{Scope: sc, Epoch: 1}, copies[0])
		_, purgeErr := s.Checkpoints.Purge(t.Context(), memy.PurgeBatch{
			OperationID: "forget", Scope: sc, Epoch: 1, Chunk: 1,
			Selector: memy.Selector{Kind: memy.SelectRecord, ID: "derived1"}, Records: []string{"derived1"},
		})
		// Assert: only the copy that was really written in this epoch is left.
		if putErr != nil || purgeErr != nil || stored(t, dir) != [2]int{1, 1} {
			t.Fatalf("put=%v purge=%v stored=%v", putErr, purgeErr, stored(t, dir))
		}
	})
}

// The service limits a reply. A copy over that limit can never be delivered.
func TestRemoteDeletesOversizedCopy(t *testing.T) {
	// Arrange.
	s, c := storeOmitted(t, 1)
	damage(t, c.dir, "UPDATE artifacts SET data=data||zeroblob(7000000)")
	server := httptest.NewServer(checkpoint.Handler(s.Checkpoints, "test"))
	t.Cleanup(server.Close)
	reader := checkpoint.Remote{Endpoint: server.URL, Token: "test", Identity: "remote", Client: server.Client()}
	// Act.
	got, err := checkpoint.ReadValidated(
		t.Context(), reader, s.Engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
	// Assert.
	if !errors.Is(err, memy.ErrBudget) || got.Data != nil || stored(t, c.dir) != [2]int{} {
		t.Fatalf("err=%v stored=%v", err, stored(t, c.dir))
	}
}

// answering replaces one reply of the service.
func answering(t *testing.T, s *host.Session, number int, answer []byte) checkpoint.Remote {
	t.Helper()
	service := checkpoint.Handler(s.Checkpoints, "test")
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls != number {
			service.ServeHTTP(w, r)
			return
		}
		_, _ = w.Write(answer)
	}))
	t.Cleanup(server.Close)
	return checkpoint.Remote{Endpoint: server.URL, Token: "test", Identity: "remote", Client: server.Client()}
}

// strangeAnswers are successful HTTP replies that do not come from the service.
func strangeAnswers() map[string][]byte {
	answers := map[string][]byte{
		"null":       []byte(`null`),
		"unreadable": []byte(`<html>`),
		"too long":   bytes.Repeat([]byte("x"), 8<<20+1),
	}
	for _, code := range []string{
		"", "stale", "conflict", "not_found", "schema", "budget", "scope", "invalid", "unknown", "new",
	} {
		for _, key := range []string{"", "other"} {
			answers[fmt.Sprintf("code=%q key=%q", code, key)] = fmt.Appendf(nil, `{"key":%q,"error":%q}`, key, code)
		}
	}
	return answers
}

// unknownOnly reports that nothing definite is claimed about the operation.
func unknownOnly(err error) bool {
	for _, class := range []error{
		memy.ErrStaleInput, memy.ErrConflict, memy.ErrNotFound, memy.ErrSchema, memy.ErrBudget, memy.ErrInvalid,
		memy.ErrScopeViolation,
	} {
		if errors.Is(err, class) {
			return false
		}
	}
	return errors.Is(err, memy.ErrUnknownOutcome)
}

// Only the service can say that the stored copy is damaged.
func TestStrangeAnswerKeepsCopy(t *testing.T) {
	answers := strangeAnswers()
	answers["own key only"] = nil
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			if answer == nil {
				answer = fmt.Appendf(nil, `{"key":%q}`, c.key)
			}
			reader := answering(t, s, 1, answer)
			read := func() (checkpoint.Delivery[host.Result], error) {
				return checkpoint.ReadValidated(
					t.Context(), reader, s.Engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
			}
			// Act.
			got, err := read()
			kept := stored(t, c.dir)
			_, retryErr := read()
			// Assert.
			if !unknownOnly(err) || got.Data != nil || kept != [2]int{1, 2} || retryErr != nil {
				t.Fatalf("err=%v kept=%v retry=%v", err, kept, retryErr)
			}
		})
	}
}

func TestStrangeAnswerIsNotADeletion(t *testing.T) {
	for name, answer := range strangeAnswers() {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			damage(t, c.dir, "UPDATE artifacts SET data=CAST('x' AS BLOB)")
			reader := answering(t, s, 2, answer)
			// Act.
			got, err := checkpoint.ReadValidated(
				t.Context(), reader, s.Engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
			// Assert.
			if !errors.Is(err, memy.ErrSchema) || !errors.Is(err, memy.ErrUnknownOutcome) ||
				errors.Is(err, memy.ErrNotFound) || errors.Is(err, memy.ErrStaleInput) || got.Data != nil ||
				stored(t, c.dir) != [2]int{1, 2} {
				t.Fatalf("err=%v stored=%v", err, stored(t, c.dir))
			}
		})
	}
}

func TestStrangeAnswerIsNotAWrite(t *testing.T) {
	for name, answer := range strangeAnswers() {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			damage(t, c.dir, "DELETE FROM lineage; DELETE FROM artifacts")
			writer := answering(t, s, 1, answer)
			fence := memy.EpochFence{Scope: c.scope}
			// Act.
			key, err := writer.Put(t.Context(), fence, c.backup)
			lost := stored(t, c.dir)
			retried, retryErr := writer.Put(t.Context(), fence, c.backup)
			// Assert.
			if !unknownOnly(err) || key != "" || lost != [2]int{} ||
				retryErr != nil || retried != c.key || stored(t, c.dir) != [2]int{1, 2} {
				t.Fatalf("key=%q err=%v lost=%v retried=%q retry=%v", key, err, lost, retried, retryErr)
			}
		})
	}
}

func TestStrangeAnswerIsNotAPurge(t *testing.T) {
	for name, answer := range strangeAnswers() {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			sink := answering(t, s, 1, answer)
			// Act.
			ack, err := sink.Purge(t.Context(), memy.PurgeBatch{
				Scope: c.scope, OperationID: "forget", Epoch: 1, Chunk: 1,
				Selector: memy.Selector{Kind: memy.SelectScope},
			})
			// Assert.
			if !unknownOnly(err) || ack != (memy.PurgeAck{}) || stored(t, c.dir) != [2]int{1, 2} {
				t.Fatalf("ack=%+v err=%v stored=%v", ack, err, stored(t, c.dir))
			}
		})
	}
}

// hookedAuthority runs a change before one check.
type hookedAuthority struct {
	*reference.Policy[string]

	before int
	change func()
}

func (a *hookedAuthority) Check(ctx context.Context, identity string, access memy.Access) (memy.Decision, error) {
	a.before--
	if a.before == 0 {
		a.change()
	}
	return a.Policy.Check(ctx, identity, access)
}

// Between Fence and the final gate the scope may move on without touching this copy.
func TestUnrelatedChangeKeepsCopy(t *testing.T) {
	forget := func(t *testing.T, s *host.Session, sc memy.Scope) { withdrawB(t, s, sc) }
	for name, test := range map[string]struct {
		change    func(*testing.T, *host.Session, memy.Scope)
		delivered bool
	}{
		"completed forget": {change: forget, delivered: true},
		"pending forget": {change: func(t *testing.T, s *host.Session, sc memy.Scope) {
			s.Checkpoints.FailPurge(errors.New("offline"))
			withdrawB(t, s, sc)
		}},
		"closed canonical store": {change: func(t *testing.T, s *host.Session, _ memy.Scope) {
			if err := s.Canonical.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange: the copy depends on a only.
			dir, sc := t.TempDir(), scope()
			s := openSession(t, dir)
			a := commit(t, s, sc, "a", "short", 0)
			commit(t, s, sc, "b", "other", 0)
			key, _, _ := persist(t, s, sc, "copy", a)
			engine := engineWith(t, s, &hookedAuthority{
				Policy: s.Policy, before: 3, change: func() { test.change(t, s, sc) },
			})
			// Act.
			got, err := checkpoint.ReadValidated(
				t.Context(), s.Checkpoints, engine, "reader", sc, host.Purpose, key, host.Decode)
			// Assert.
			if (err == nil) != test.delivered || (got.Data != nil) != test.delivered || stored(t, dir) != [2]int{1, 1} {
				t.Fatalf("data=%q err=%v stored=%v", got.Data, err, stored(t, dir))
			}
		})
	}
}

func TestEndlessChangesWithholdAndKeepCopy(t *testing.T) {
	// Arrange: another record is forgotten before every final gate.
	dir, sc := t.TempDir(), scope()
	s := openSession(t, dir)
	refs := []memy.RevisionRef{commit(t, s, sc, "a", "short", 0)}
	for i := range 6 {
		refs = append(refs, commit(t, s, sc, fmt.Sprint("other", i), "value", 0))
	}
	key, _, _ := persist(t, s, sc, "copy", refs[0])
	authority := &hookedAuthority{Policy: s.Policy, before: 3}
	authority.change = func() {
		refs = refs[:len(refs)-1]
		receipt, err := s.Forget(t.Context(), sc, memy.RevisionRef{
			RecordID: fmt.Sprint("other", len(refs)-1), Revision: 1,
		})
		if err != nil || receipt.State != memy.PurgeComplete {
			t.Errorf("receipt=%+v err=%v", receipt, err)
		}
		authority.before = 3 // after both checks of the next Fence
	}
	// Act.
	got, err := checkpoint.ReadValidated(
		t.Context(), s.Checkpoints, engineWith(t, s, authority), "reader", sc, host.Purpose, key, host.Decode)
	again, againErr := s.Read(t.Context(), sc, key)
	// Assert.
	if err == nil || errors.Is(err, memy.ErrStaleInput) || got.Data != nil || len(refs) != 4 {
		t.Fatalf("data=%q err=%v left=%d", got.Data, err, len(refs))
	}
	if againErr != nil || again.Data == nil || stored(t, dir) != [2]int{1, 1} {
		t.Fatalf("again err=%v stored=%v", againErr, stored(t, dir))
	}
}

// refusingSources confirms no source.
type refusingSources struct {
	*reference.Registry[string]

	fault error
}

func (r refusingSources) Validate(context.Context, memy.Scope, memy.Source[string]) error {
	return r.fault
}

// Only a source known to be gone or changed proves anything about the copy.
func TestUnconfirmedSource(t *testing.T) {
	for name, test := range map[string]struct {
		fault   error
		deleted int
	}{
		"changed":     {fault: memy.ErrStaleInput, deleted: 1},
		"withdrawn":   {fault: fmt.Errorf("host: %w", memy.ErrNotFound), deleted: 1},
		"unspecified": {fault: memy.ErrSourceUnavailable, deleted: 1},
		"unexplained": {fault: errors.New("i/o timeout")},
		"unavailable": {fault: memy.ErrUnavailable},
		"canceled":    {fault: context.Canceled},
		"causeless":   {fault: causeless{}},
		"mixed":       {fault: errors.Join(memy.ErrNotFound, errors.New("i/o timeout"))},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			reader := &countingReader{Store: s.Checkpoints}
			engine := engineOver(t, s, s.Canonical, refusingSources{Registry: s.Sources, fault: test.fault})
			// Act.
			got, err := checkpoint.ReadValidated(
				t.Context(), reader, engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
			// Assert.
			if !errors.Is(err, memy.ErrSourceUnavailable) || got.Data != nil || reader.deleted != test.deleted {
				t.Fatalf("data=%q err=%v deleted=%d", got.Data, err, reader.deleted)
			}
		})
	}
}

// causeless is a host error that promises a list of causes and has none.
type causeless struct{}

func (causeless) Error() string   { return "i/o timeout" }
func (causeless) Unwrap() []error { return nil }

// failingStore fails one canonical read of a record head.
type failingStore struct {
	memy.Store

	skip  int
	fault error
}

type failingBucket struct {
	memy.Bucket

	store *failingStore
}

func (s *failingStore) FencedView(ctx context.Context, sc memy.Scope, fn func(memy.Bucket) error) error {
	return s.Store.FencedView(ctx, sc, func(b memy.Bucket) error { return fn(failingBucket{Bucket: b, store: s}) })
}

func (b failingBucket) Get(key string) (memy.Value, error) {
	if strings.HasPrefix(key, "head/") {
		b.store.skip--
		if b.store.skip == -1 {
			return memy.Value{}, b.store.fault
		}
	}
	return b.Bucket.Get(key)
}

// The engine reports such a read as ErrStaleInput joined with the real cause.
func TestCanonicalFaultKeepsCopy(t *testing.T) {
	for name, fault := range map[string]error{
		"io": errors.New("disk I/O error"), "closed": memy.ErrClosed, "schema": memy.ErrSchema,
		"unavailable": memy.ErrUnavailable, "deadline": context.DeadlineExceeded,
	} {
		for skip := range 4 {
			t.Run(fmt.Sprint(name, skip), func(t *testing.T) {
				// Arrange.
				s, c := storeOmitted(t, 1)
				store := &failingStore{Store: s.Canonical, skip: skip, fault: fault}
				// Act.
				got, err := checkpoint.ReadValidated(t.Context(), s.Checkpoints, engineOver(t, s, store, s.Sources),
					"reader", c.scope, host.Purpose, c.key, host.Decode)
				// Assert.
				if store.skip >= 0 || !errors.Is(err, fault) || got.Data != nil || stored(t, c.dir) != [2]int{1, 2} {
					t.Fatalf("skip=%d data=%q err=%v stored=%v", store.skip, got.Data, err, stored(t, c.dir))
				}
			})
		}
	}
}

func engineOver(
	t *testing.T, s *host.Session, store memy.Store, sources memy.Sources[string],
) *memy.Engine[string, string, string] {
	t.Helper()
	engine, err := memy.New(memy.Config[string, string, string]{
		Store: store, Authority: s.Policy, Sources: sources, Clock: s.Clock,
		Retention:    reference.Retain[string]{Version: "retain"},
		PayloadCodec: memy.JSONCodec[string]{}, ReferenceCodec: memy.JSONCodec[string]{},
		Sinks: []memy.Sink{s.Checkpoints},
	})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// Evidence names ancestors that are not dependencies of the copy by themselves.
func TestForgottenAncestor(t *testing.T) {
	for name, test := range map[string]struct {
		mode    memy.ReconcileMode
		lineage bool
		kept    bool
	}{
		"related only": {mode: memy.Append, kept: true},
		"derived from": {mode: memy.Append, lineage: true}, // the canonical purge removes the descendant too
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			dir, sc := t.TempDir(), scope()
			s := openSession(t, dir)
			b := commit(t, s, sc, "b", "ancestor", 0)
			var lineage []memy.RevisionRef
			if test.lineage {
				lineage = []memy.RevisionRef{b}
			}
			d := commitFrom(t, s, sc, "d", "descendant", 0, lineage, memy.Reconciliation{
				Mode: test.mode, Related: []memy.RevisionRef{b}, PolicyVersion: "resolver", Basis: "reviewed",
			})
			key, _, _ := persist(t, s, sc, "copy", d)
			// Act.
			receipt := withdrawB(t, s, sc)
			got, err := s.Read(t.Context(), sc, key)
			// Assert.
			if receipt.State != memy.PurgeComplete || (err == nil) != test.kept || (got.Data != nil) != test.kept {
				t.Fatalf("receipt=%+v data=%q err=%v", receipt, got.Data, err)
			}
		})
	}
}

// The same moment, but the forgotten record is a dependency.
func TestRelatedForgetDuringReadRemovesCopy(t *testing.T) {
	// Arrange: the sink misses the purge, so only the read can delete the copy.
	s, c := storeOmitted(t, 1)
	engine := engineWith(t, s, &hookedAuthority{Policy: s.Policy, before: 3, change: func() {
		withdrawB(t, s, c.scope)
		if _, err := s.Checkpoints.Put(t.Context(), memy.EpochFence{Scope: c.scope, Epoch: 1}, c.backup); err != nil {
			t.Error(err)
		}
	}})
	// Act.
	got, err := checkpoint.ReadValidated(
		t.Context(), s.Checkpoints, engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
	// Assert.
	if err == nil || got.Data != nil || stored(t, c.dir) != [2]int{} {
		t.Fatalf("data=%q err=%v stored=%v", got.Data, err, stored(t, c.dir))
	}
}

// interruptedAuthority answers with a fault after a number of checks.
type interruptedAuthority struct {
	*reference.Policy[string]

	left   int
	fault  error
	change func(*memy.Decision) // edits the decision instead of a fault
}

func (a *interruptedAuthority) Check(ctx context.Context, identity string, access memy.Access) (memy.Decision, error) {
	if a.left == 0 {
		if a.change != nil {
			decision, err := a.Policy.Check(ctx, identity, access)
			a.change(&decision)
			return decision, err
		}
		if a.fault != nil {
			return memy.Decision{}, a.fault
		}
		return memy.Decision{}, nil
	}
	a.left--
	return a.Policy.Check(ctx, identity, access)
}

func engineWith(
	t *testing.T, s *host.Session, authority memy.Authority[string],
) *memy.Engine[string, string, string] {
	t.Helper()
	engine, err := memy.New(memy.Config[string, string, string]{
		Store: s.Canonical, Authority: authority, Sources: s.Sources, Clock: s.Clock,
		Retention:    reference.Retain[string]{Version: "retain"},
		PayloadCodec: memy.JSONCodec[string]{}, ReferenceCodec: memy.JSONCodec[string]{},
		Sinks: []memy.Sink{s.Checkpoints},
	})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// The gate says nothing about the copy if the rights to read are lost on the way.
func TestInterruptedReaderKeepsCopy(t *testing.T) {
	for name, test := range map[string]struct{ fault, want error }{
		"denied":      {fault: nil, want: memy.ErrUnauthorized},
		"unavailable": {fault: errors.New("offline"), want: memy.ErrUnavailable},
		"canceled":    {fault: context.Canceled, want: context.Canceled},
	} {
		for allowed := range 4 {
			t.Run(fmt.Sprint(name, allowed), func(t *testing.T) {
				// Arrange.
				s, c := storeOmitted(t, 1)
				authority := &interruptedAuthority{Policy: s.Policy, left: allowed, fault: test.fault}
				engine := engineWith(t, s, authority)
				// Act.
				got, readErr := checkpoint.ReadValidated(
					t.Context(), s.Checkpoints, engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
				kept, keptErr := s.Read(t.Context(), c.scope, c.key)
				// Assert.
				if !errors.Is(readErr, test.want) || got.Data != nil || authority.left != 0 {
					t.Fatalf("got=%+v err=%v left=%d", got, readErr, authority.left)
				}
				if keptErr != nil || !bytes.Equal(kept.Data, c.backup.Data) {
					t.Fatalf("kept err=%v", keptErr)
				}
			})
		}
	}
}

func TestChangedDecisionKeepsCopy(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*memy.Decision)
		want   error
	}{
		"policy version":  {change: func(d *memy.Decision) { d.PolicyVersion = "next" }, want: memy.ErrStaleAcceptance},
		"narrowed fields": {change: func(d *memy.Decision) { d.Fields = []string{"output"} }, want: memy.ErrUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			engine := engineWith(t, s, &interruptedAuthority{Policy: s.Policy, left: 3, change: test.change})
			// Act.
			got, err := checkpoint.ReadValidated(
				t.Context(), s.Checkpoints, engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
			_, keptErr := s.Read(t.Context(), c.scope, c.key)
			// Assert.
			if !errors.Is(err, test.want) || got.Data != nil || keptErr != nil {
				t.Fatalf("got=%+v err=%v kept=%v", got, err, keptErr)
			}
		})
	}
}

// endingAuthority lets the call end during its last check.
type endingAuthority struct {
	*reference.Policy[string]

	left int
	end  func()
}

func (a *endingAuthority) Check(ctx context.Context, identity string, access memy.Access) (memy.Decision, error) {
	decision, err := a.Policy.Check(ctx, identity, access)
	a.left--
	if a.left == 0 {
		a.end()
		<-ctx.Done()
	}
	return decision, err
}

// countingReader deletes nothing and does not look at the context.
type countingReader struct {
	*checkpoint.Store

	deleted int
}

func (r *countingReader) Invalidate(context.Context, memy.Scope, string) error {
	r.deleted++
	return nil
}

func TestEndedCallDoesNotDeleteCopy(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			ctx, cancel := context.WithCancel(t.Context())
			end := cancel
			if errors.Is(want, context.DeadlineExceeded) {
				ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
				end = func() {}
			}
			defer cancel()
			reader := &countingReader{Store: s.Checkpoints}
			engine := engineWith(t, s, &endingAuthority{Policy: s.Policy, left: 4, end: end})
			// Act.
			got, err := checkpoint.ReadValidated(
				ctx,
				reader,
				engine,
				"reader",
				c.scope,
				host.Purpose,
				c.key,
				host.Decode,
			)
			// Assert.
			if !errors.Is(err, want) || got.Data != nil || reader.deleted != 0 {
				t.Fatalf("got=%+v err=%v deleted=%d", got, err, reader.deleted)
			}
		})
	}
}

// Only a verdict about the bytes deletes them. A decoder may also fail by itself.
func TestDecoderFailure(t *testing.T) {
	for name, test := range map[string]struct {
		fault error
		want  [2]int
	}{
		"damaged":       {fault: errors.Join(memy.ErrSchema, errors.New("offset 7")), want: [2]int{}},
		"oversized":     {fault: memy.ErrBudget, want: [2]int{}},
		"foreign scope": {fault: memy.ErrScopeViolation, want: [2]int{}},
		"wrong setup":   {fault: memy.ErrInvalid, want: [2]int{1, 2}},
		"unavailable":   {fault: memy.ErrUnavailable, want: [2]int{1, 2}},
		"canceled":      {fault: context.Canceled, want: [2]int{1, 2}},
		"unexplained":   {fault: errors.New("no key"), want: [2]int{1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, c := storeOmitted(t, 1)
			decode := func(memy.Scope, []memy.RevisionRef, []byte) (string, error) { return "partial", test.fault }
			// Act.
			got, err := checkpoint.ReadValidated(
				t.Context(), s.Checkpoints, s.Engine, "reader", c.scope, host.Purpose, c.key, decode)
			// Assert.
			if !errors.Is(err, test.fault) || got.Data != nil || got.Value != "" || stored(t, c.dir) != test.want {
				t.Fatalf("got=%+v err=%v stored=%v", got, err, stored(t, c.dir))
			}
		})
	}
}

// redirecting serves each request and then answers with a redirect. It counts the
// requests that it received and those that reached the other server.
func redirecting(t *testing.T, service http.Handler, status int, target string) (*httptest.Server, *[2]int) {
	t.Helper()
	counts := new([2]int)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counts[1]++
		service.ServeHTTP(w, r)
	}))
	t.Cleanup(other.Close)
	if target == "other server" {
		target = other.URL
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counts[0]++
		service.ServeHTTP(httptest.NewRecorder(), r)
		if target != "" {
			w.Header().Set("Location", target)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(gateway.Close)
	return gateway, counts
}

// A redirect must not send the copy elsewhere, and its status is not an answer.
func TestRemoteDoesNotFollowRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, target := range []string{"other server", "/", "http://[::1", ""} {
			t.Run(fmt.Sprintf("%d %q", status, target), func(t *testing.T) {
				// Arrange.
				s, c := storeOmitted(t, 1)
				damage(t, c.dir, "DELETE FROM lineage; DELETE FROM artifacts")
				gateway, counts := redirecting(t, checkpoint.Handler(s.Checkpoints, "test"), status, target)
				remote := checkpoint.Remote{
					Endpoint: gateway.URL, Token: "test", Identity: "remote", Client: gateway.Client(),
				}
				// Act.
				key, putErr := remote.Put(t.Context(), memy.EpochFence{Scope: c.scope}, c.backup)
				written := stored(t, c.dir)
				got, readErr := checkpoint.ReadValidated(
					t.Context(), remote, s.Engine, "reader", c.scope, host.Purpose, c.key, host.Decode)
				kept := stored(t, c.dir)
				invalidateErr := remote.Invalidate(t.Context(), c.scope, c.key)
				ack, purgeErr := remote.Purge(t.Context(), memy.PurgeBatch{
					Scope: c.scope, OperationID: "forget", Epoch: 1, Chunk: 1,
					Selector: memy.Selector{Kind: memy.SelectScope},
				})
				// Assert.
				for name, err := range map[string]error{
					"put": putErr, "read": readErr, "invalidate": invalidateErr, "purge": purgeErr,
				} {
					if !unknownOnly(err) || !errors.Is(err, memy.ErrUnavailable) {
						t.Errorf("%s: %v", name, err)
					}
				}
				if *counts != [2]int{4, 0} || key != "" || got.Data != nil || ack != (memy.PurgeAck{}) ||
					written != [2]int{1, 2} || kept != written {
					t.Errorf("received, forwarded=%v key=%q written=%v kept=%v", *counts, key, written, kept)
				}
			})
		}
	}
}

func TestRemoteLostConnectionIsUnknown(t *testing.T) {
	// Arrange.
	s, c := storeOmitted(t, 1)
	server := httptest.NewServer(checkpoint.Handler(s.Checkpoints, "test"))
	remote := checkpoint.Remote{Endpoint: server.URL, Token: "test", Identity: "remote", Client: server.Client()}
	server.Close()
	// Act.
	_, err := remote.Load(t.Context(), c.scope, c.key)
	// Assert.
	if !unknownOnly(err) || !errors.Is(err, memy.ErrUnavailable) {
		t.Fatal(err)
	}
}

// Without a key no reply could be recognized, so the request is not sent.
func TestRemoteRequiresKey(t *testing.T) {
	// Arrange.
	_, c := storeOmitted(t, 1)
	sent := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent++
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)
	remote := checkpoint.Remote{Endpoint: server.URL, Token: "test", Identity: "remote", Client: server.Client()}
	// Act.
	loaded, loadErr := remote.Load(t.Context(), c.scope, "")
	invalidateErr := remote.Invalidate(t.Context(), c.scope, "")
	ack, purgeErr := remote.Purge(t.Context(), memy.PurgeBatch{
		Scope: c.scope, Epoch: 1, Chunk: 1, Selector: memy.Selector{Kind: memy.SelectScope},
	})
	key, putErr := remote.Put(t.Context(), memy.EpochFence{Scope: c.scope}, checkpoint.Artifact{Scope: c.scope})
	// Assert.
	for name, err := range map[string]error{
		"load": loadErr, "invalidate": invalidateErr, "purge": purgeErr, "put": putErr,
	} {
		if !errors.Is(err, memy.ErrInvalid) || errors.Is(err, memy.ErrUnknownOutcome) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if sent != 0 || loaded.Data != nil || ack != (memy.PurgeAck{}) || key != "" || stored(t, c.dir) != [2]int{1, 2} {
		t.Errorf("sent=%d loaded=%+v ack=%+v key=%q", sent, loaded, ack, key)
	}
}

// A refusal of the service itself stays definite.
func TestRemoteRefusalIsDefinite(t *testing.T) {
	// Arrange.
	s, c := storeOmitted(t, 1)
	server := httptest.NewServer(checkpoint.Handler(s.Checkpoints, "test"))
	t.Cleanup(server.Close)
	remote := checkpoint.Remote{Endpoint: server.URL, Token: "test", Identity: "remote", Client: server.Client()}
	other, large := c.backup, c.backup
	other.Data = []byte("other")
	large.Data = make([]byte, 7<<20)
	fence := memy.EpochFence{Scope: c.scope}
	// Act.
	_, conflictErr := remote.Put(t.Context(), fence, other)
	_, largeErr := remote.Put(t.Context(), fence, large)
	_, missingErr := remote.Load(t.Context(), c.scope, "missing")
	kept := stored(t, c.dir)
	receipt := withdrawB(t, s, c.scope)
	_, staleErr := remote.Put(t.Context(), fence, c.backup)
	_, staleAckErr := remote.Purge(t.Context(), memy.PurgeBatch{
		Scope: c.scope, OperationID: "older", Epoch: 0, Chunk: 1, Selector: memy.Selector{Kind: memy.SelectScope},
	})
	// Assert.
	for name, test := range map[string]struct{ got, want error }{
		"conflict": {conflictErr, memy.ErrConflict},
		"large":    {largeErr, memy.ErrBudget},
		"missing":  {missingErr, memy.ErrNotFound},
		"stale":    {staleErr, memy.ErrStaleInput},
		"purge":    {staleAckErr, memy.ErrInvalid},
	} {
		if !errors.Is(test.got, test.want) || errors.Is(test.got, memy.ErrUnknownOutcome) {
			t.Errorf("%s: %v", name, test.got)
		}
	}
	if kept != [2]int{1, 2} || stored(t, c.dir) != [2]int{} {
		t.Errorf("kept=%v stored=%v receipt=%+v", kept, stored(t, c.dir), receipt)
	}
}

// checkpoints is what the store and its remote client both offer.
type checkpoints interface {
	checkpoint.Reader
	Put(ctx context.Context, fence memy.EpochFence, a checkpoint.Artifact) (string, error)
	Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error)
}

// refusals makes the store refuse in every way that it decides before writing.
func refusals(ctx context.Context, target checkpoints, c omittedCopy) map[string]error {
	fence := memy.EpochFence{Scope: c.scope, Epoch: 5}
	batch := memy.PurgeBatch{
		Scope:       c.scope,
		OperationID: "op",
		Epoch:       5,
		Chunk:       1,
		Selector:    memy.Selector{Kind: memy.SelectRecord, ID: "z"},
		Records:     []string{"z"},
	}
	found := make(map[string]error)
	put := func(name string, change func(*memy.EpochFence, *checkpoint.Artifact)) {
		f, a := fence, c.backup
		change(&f, &a)
		_, found["put "+name] = target.Put(ctx, f, a)
	}
	purge := func(name string, change func(*memy.PurgeBatch)) {
		b := batch
		change(&b)
		_, found["purge "+name] = target.Purge(ctx, b)
	}
	put("conflict", func(_ *memy.EpochFence, a *checkpoint.Artifact) { a.Data = []byte("other") })
	put("stale", func(f *memy.EpochFence, _ *checkpoint.Artifact) { f.Epoch = 4 })
	put("other fence", func(f *memy.EpochFence, _ *checkpoint.Artifact) { f.Scope.Subject = "other" })
	put("epoch", func(f *memy.EpochFence, _ *checkpoint.Artifact) { f.Epoch = memy.MaxVersion + 1 })
	put("no data", func(_ *memy.EpochFence, a *checkpoint.Artifact) { a.Data = nil })
	put("no lineage", func(_ *memy.EpochFence, a *checkpoint.Artifact) { a.Lineage = nil })
	purge("other subject", func(b *memy.PurgeBatch) {
		b.Selector, b.Records = memy.Selector{Kind: memy.SelectSubject, ID: "nobody"}, nil
	})
	purge("no epoch", func(b *memy.PurgeBatch) { b.Epoch = 0 })
	purge("no chunk", func(b *memy.PurgeBatch) { b.Chunk = 0 })
	purge("no scope", func(b *memy.PurgeBatch) { b.Scope = memy.Scope{} })
	purge("no selector", func(b *memy.PurgeBatch) { b.Selector = memy.Selector{} })
	_, found["load missing"] = target.Load(ctx, c.scope, "missing")
	_, found["load no scope"] = target.Load(ctx, memy.Scope{}, c.key)
	found["invalidate no scope"] = target.Invalidate(ctx, memy.Scope{}, c.key)
	return found
}

// The remote client reports the same class of refusal as the store itself.
func TestRemoteKeepsRefusalClass(t *testing.T) {
	// Arrange.
	s, c := storeOmitted(t, 1)
	server := httptest.NewServer(checkpoint.Handler(s.Checkpoints, "test"))
	t.Cleanup(server.Close)
	remote := checkpoint.Remote{
		Endpoint: server.URL, Token: "test", Identity: s.Checkpoints.Name(), Client: server.Client(),
	}
	if _, err := s.Checkpoints.Put(t.Context(), memy.EpochFence{Scope: c.scope, Epoch: 5}, c.backup); err != nil {
		t.Fatal(err)
	}
	// Act.
	local, far := refusals(t.Context(), s.Checkpoints, c), refusals(t.Context(), remote, c)
	// Assert.
	seen := make(map[error]bool)
	for name, err := range local {
		if err == nil || errors.Is(far[name], memy.ErrUnknownOutcome) {
			t.Errorf("%s: local=%v remote=%v", name, err, far[name])
		}
		for _, class := range []error{
			memy.ErrStaleInput, memy.ErrConflict, memy.ErrNotFound, memy.ErrSchema, memy.ErrInvalid,
			memy.ErrScopeViolation,
		} {
			seen[class] = seen[class] || errors.Is(err, class)
			if errors.Is(err, class) != errors.Is(far[name], class) {
				t.Errorf("%s: local=%v remote=%v", name, err, far[name])
			}
		}
	}
	if !seen[memy.ErrStaleInput] || !seen[memy.ErrConflict] || !seen[memy.ErrNotFound] || !seen[memy.ErrInvalid] ||
		!seen[memy.ErrScopeViolation] || stored(t, c.dir) != [2]int{1, 2} {
		t.Errorf("seen=%v stored=%v", seen, stored(t, c.dir))
	}
}

func TestConflictedResultIsNotStored(t *testing.T) {
	// Arrange.
	dir, sc := t.TempDir(), scope()
	s := openSession(t, dir)
	a := commit(t, s, sc, "a", "red", 0)
	c := commitFrom(t, s, sc, "c", "blue", 0, nil, memy.Reconciliation{
		Mode: memy.Conflict, Related: []memy.RevisionRef{a}, PolicyVersion: "resolver", Basis: "reviewed",
	})
	fence, err := s.Engine.Fence(t.Context(), "reader", sc, host.Purpose)
	if err != nil {
		t.Fatal(err)
	}
	result, err := memy.RecallProjected(
		t.Context(), s.Engine, "reader", sc, host.Query{Refs: []memy.RevisionRef{c}}, host.Search{},
		memy.ScoreRanker[string, string]{},
		memy.RecallOptions{
			Read:   memy.ReadOptions{Purpose: host.Purpose, IncludeConflicts: true},
			Search: memy.SearchOptions{MaxCandidates: memy.MaxSearchCandidates},
			Limit:  memy.MaxSearchCandidates,
		},
		reference.ProjectorFunc[string, string, string]{
			PolicyVersion: "host-projection",
			Apply:         func(_ context.Context, r memy.Record[string, string]) (string, error) { return r.Payload, nil },
		},
		nil,
	)
	if err != nil || len(result.Projections) != 1 || result.Projections[0].State != memy.Conflicted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	// Act.
	_, prepareErr := envelope.PrepareJSON(sc, result, host.MaxBodyBytes)
	_, err = s.Persist(t.Context(), fence, "copy", result)
	// Assert.
	if prepareErr != nil || !errors.Is(err, memy.ErrStaleInput) || stored(t, dir) != [2]int{} {
		t.Fatalf("prepare=%v persist=%v stored=%v", prepareErr, err, stored(t, dir))
	}
}
