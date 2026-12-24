package memy_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/store/sqlite"
)

type reviewPolicy struct {
	separate, unrestricted bool
	expires                time.Time
}

func (p reviewPolicy) Check(_ context.Context, actor principal, access memy.Access) (memy.Decision, error) {
	version := "acl/v1"
	if p.separate {
		version += "/" + access.Purpose
	}
	allowed := actor.actor == "57" &&
		(p.unrestricted || access.Action != memy.ActionAccept || access.Purpose == "support")
	var deadline time.Time
	if access.Action == memy.ActionAccept {
		deadline = p.expires
	}
	return memy.Decision{
		Allowed:       allowed,
		Actor:         actor.actor,
		Scope:         access.Scope,
		PolicyVersion: version,
		ExpiresAt:     deadline,
	}, nil
}

func reviewFixture(t *testing.T, backend string, policy reviewPolicy) (fixture, string) {
	t.Helper()
	var store memy.Store
	var path string
	if backend == "sqlite" {
		path = filepath.Join(t.TempDir(), "purpose.db")
		db, err := sqlite.Open(t.Context(), path, sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		store = db
	}
	f := newFixture(t, store)
	f.actor = principal{actor: "57"}
	f.config.Authority = policy
	return reloadEngine(t, f), path
}

func reviewRequest(t *testing.T, f fixture, p memy.Proposal[preference, sourceRef], purpose string) memy.CommitRequest {
	t.Helper()
	a, err := f.engine.Accept(t.Context(), f.actor, f.scope, p.ID, p.Digest, p.Revision, purpose)
	if err != nil {
		t.Fatal(err)
	}
	return memy.CommitRequest{OperationID: "commit", ProposalID: p.ID, Acceptance: a, RecordID: "primary",
		Reconcile: memy.Reconciliation{Mode: memy.Append, PolicyVersion: "resolve/v1", Basis: "ticket"}}
}

func TestPurpose(t *testing.T)               { checkPurpose(t, false) }
func TestPurposeSpecificPolicy(t *testing.T) { checkPurpose(t, true) }

func checkPurpose(t *testing.T, separate bool) {
	t.Helper()
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			// Arrange
			ctx := t.Context()
			f, path := reviewFixture(t, backend, reviewPolicy{separate: separate})
			p := f.propose(t, "review", "ticket", memy.Interval{})
			_, denied := f.engine.Accept(ctx, f.actor, f.scope, p.ID, p.Digest, p.Revision, "marketing")
			req := reviewRequest(t, f, p, "support")
			if path != "" {
				f = reopenFixture(t, f, path)
			}

			// Act
			wrong, err := f.engine.Commit(ctx, f.actor, f.scope, "marketing", req)
			_, missing := f.engine.Get(ctx, f.actor, f.scope, req.RecordID, memy.ReadOptions{Purpose: "marketing"})
			good, success := f.engine.Commit(ctx, f.actor, f.scope, "support", req)
			if path != "" {
				f = reopenFixture(t, f, path)
			}
			replay, replayErr := f.engine.Commit(ctx, f.actor, f.scope, "support", req)
			_, conflict := f.engine.Commit(ctx, f.actor, f.scope, "marketing", req)
			record, readErr := f.engine.Get(ctx, f.actor, f.scope, req.RecordID, memy.ReadOptions{Purpose: "marketing"})

			// Assert
			if !errors.Is(denied, memy.ErrUnauthorized) || !errors.Is(err, memy.ErrStaleAcceptance) ||
				wrong.CanonicalCommitted ||
				!errors.Is(missing, memy.ErrNotFound) {
				t.Errorf("denied=%v receipt=%+v err=%v get=%v", denied, wrong, err, missing)
			}
			if success != nil || !good.CanonicalCommitted || replayErr != nil || good != replay ||
				!errors.Is(conflict, memy.ErrConflict) ||
				readErr != nil ||
				record.Revision != 1 {
				t.Fatalf(
					"commit=%v replay=%v conflict=%v read=%v revision=%d",
					success,
					replayErr,
					conflict,
					readErr,
					record.Revision,
				)
			}
		})
	}
}

func TestPurposeReplacement(t *testing.T) {
	schemas := compileSchemas(t)
	for _, backend := range []string{"memory", "sqlite"} {
		for _, purpose := range []string{"", "Support", "marketing"} {
			t.Run(backend+"/"+purpose, func(t *testing.T) {
				// Arrange
				ctx := t.Context()
				f, path := reviewFixture(t, backend, reviewPolicy{unrestricted: true})
				p := f.propose(t, "proposal", "fact", memy.Interval{})
				old := reviewRequest(t, f, p, "support")
				forged := old
				forged.Acceptance.Purpose = purpose

				// Act
				refused, err := f.engine.Commit(ctx, f.actor, f.scope, purpose, forged)
				fresh := reviewRequest(t, f, p, purpose)
				inspectWireDocuments(t, f, schemas, make(map[string]bool))
				if path != "" {
					f = reopenFixture(t, f, path)
				}
				stale, staleErr := f.engine.Commit(ctx, f.actor, f.scope, "support", old)
				_, missing := f.engine.Get(ctx, f.actor, f.scope, old.RecordID, memy.ReadOptions{})
				result, commitErr := f.engine.Commit(ctx, f.actor, f.scope, purpose, fresh)

				// Assert
				if !errors.Is(err, memy.ErrStaleAcceptance) || refused.CanonicalCommitted ||
					!errors.Is(staleErr, memy.ErrStaleAcceptance) ||
					stale.CanonicalCommitted ||
					!errors.Is(missing, memy.ErrNotFound) {
					t.Errorf("forged=%v stale=%v read=%v", err, staleErr, missing)
				}
				if old.Acceptance.Purpose != "support" || fresh.Acceptance.Purpose != purpose ||
					fresh.Acceptance.Digest != old.Acceptance.Digest ||
					commitErr != nil ||
					result.Revision != 1 {
					t.Fatalf("review=%+v commit=%+v err=%v", fresh.Acceptance, result, commitErr)
				}
			})
		}
	}
}

func TestPurposeExpiry(t *testing.T) {
	schemas := compileSchemas(t)
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			// Arrange
			f, path := reviewFixture(t, backend, reviewPolicy{})
			deadline := f.clock.Now().Add(time.Hour)
			f.config.Authority = reviewPolicy{expires: deadline}
			f = reloadEngine(t, f)
			p := f.propose(t, "proposal", "fact", memy.Interval{})
			req := reviewRequest(t, f, p, "support")
			if path != "" {
				f = reopenFixture(t, f, path)
			}
			f.clock.Set(deadline)

			// Act
			inspectWireDocuments(t, f, schemas, make(map[string]bool))
			result, err := f.engine.Commit(t.Context(), f.actor, f.scope, "support", req)
			_, readErr := f.engine.Get(t.Context(), f.actor, f.scope, req.RecordID, memy.ReadOptions{})

			// Assert
			if !errors.Is(err, memy.ErrStaleAcceptance) || result.CanonicalCommitted ||
				!errors.Is(readErr, memy.ErrNotFound) {
				t.Fatalf("receipt=%+v err=%v read=%v", result, err, readErr)
			}
		})
	}
}

func TestPurposeWireContract(t *testing.T) {
	schemas := compileSchemas(t)
	const original = `"purpose":"support"`
	for _, tc := range []struct {
		name, from, to string
		rawOnly        bool
	}{
		{"missing", original + ",", "", false},
		{"null", original, `"purpose":null`, false},
		{"blank", original, `"purpose":" "`, false},
		{"utf8", original, "\"purpose\":\"\xff\"", true},
		{"duplicate", original, original + "," + original, true},
		{"mixed", `"schema":4`, `"schema":3`, false},
	} {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				// Arrange
				f, path := reviewFixture(t, backend, reviewPolicy{})
				req := reviewRequest(t, f, f.propose(t, "proposal", "fact", memy.Interval{}), "support")
				entry := storedReview(t, f)
				raw := bytes.Replace(entry.Value.Data, []byte(tc.from), []byte(tc.to), 1)
				if bytes.Equal(raw, entry.Value.Data) {
					t.Fatal("fixture did not change")
				}
				if !tc.rawOnly {
					if _, err := validateWireDocument(raw, schemas); err == nil {
						t.Fatal("schema accepted malformed value")
					}
				}
				replaceReview(t, f, entry, raw)
				if path != "" {
					f = reopenFixture(t, f, path)
				}
				checkRejectedReview(t, f, req, entry, raw)
			})
		}
	}
}

func checkRejectedReview(t *testing.T, f fixture, req memy.CommitRequest, entry memy.Entry, raw []byte) {
	t.Helper()
	ctx := t.Context()
	before := storedReview(t, f)

	// Act
	out, err := f.engine.Commit(ctx, f.actor, f.scope, "support", req)
	_, readErr := f.engine.Get(ctx, f.actor, f.scope, req.RecordID, memy.ReadOptions{})
	after := storedReview(t, f)

	// Assert
	if !errors.Is(err, memy.ErrSchema) || out.CanonicalCommitted || !errors.Is(readErr, memy.ErrNotFound) ||
		before.Value.Version != after.Value.Version || !bytes.Equal(raw, after.Value.Data) {
		t.Fatalf("commit=%+v err=%v get=%v", out, err, readErr)
	}
	replaceReview(t, f, after, entry.Value.Data)
	if receipt, retryErr := f.engine.Commit(
		ctx,
		f.actor,
		f.scope,
		"support",
		req,
	); retryErr != nil ||
		receipt.Revision != 1 {
		t.Fatalf("retry=%+v err=%v", receipt, retryErr)
	}
}

func storedReview(t *testing.T, f fixture) memy.Entry {
	t.Helper()
	var entries []memy.Entry
	err := f.config.Store.View(t.Context(), f.scope, func(b memy.Bucket) error {
		var err error
		entries, err = listEntries(b, "acceptance/")
		return err
	})
	if err != nil || len(entries) != 1 {
		t.Fatalf("acceptances=%d err=%v", len(entries), err)
	}
	return entries[0]
}

func replaceReview(t *testing.T, f fixture, entry memy.Entry, data []byte) {
	t.Helper()
	err := f.config.Store.Update(t.Context(), f.scope, func(b memy.Bucket) error {
		_, err := b.Put(entry.Key, entry.Value.Version, data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPurposeSQLiteRestore(t *testing.T) {
	// Arrange: back up a synthetic approved proposal into a separate database.
	ctx := t.Context()
	f, path := reviewFixture(t, "sqlite", reviewPolicy{})
	req := reviewRequest(t, f, f.propose(t, "proposal", "fact", memy.Interval{}), "support")
	destination := filepath.Join(t.TempDir(), "restored.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err = db.QueryRowContext(ctx, "SELECT version FROM memy_schema WHERE singleton=1").
		Scan(&version); err != nil ||
		version != 4 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if _, err = db.ExecContext(ctx, "VACUUM INTO ?", destination); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	// Act: recover the approval, retry with the correct purpose and reopen.
	f = reopenFixture(t, f, destination)
	wrong, refusal := f.engine.Commit(ctx, f.actor, f.scope, "marketing", req)
	_, missing := f.engine.Get(ctx, f.actor, f.scope, req.RecordID, memy.ReadOptions{})
	receipt, success := f.engine.Commit(ctx, f.actor, f.scope, "support", req)
	f = reopenFixture(t, f, destination)
	replay, replayErr := f.engine.Commit(ctx, f.actor, f.scope, "support", req)
	f = reopenFixture(t, f, path)
	_, original := f.engine.Get(ctx, f.actor, f.scope, req.RecordID, memy.ReadOptions{})

	// Assert: only the restored database changed.
	if !errors.Is(refusal, memy.ErrStaleAcceptance) || wrong.CanonicalCommitted ||
		!errors.Is(missing, memy.ErrNotFound) ||
		!errors.Is(original, memy.ErrNotFound) {
		t.Errorf("refusal=%v missing=%v original=%v", refusal, missing, original)
	}
	if success != nil || receipt.Revision != 1 || replayErr != nil || receipt != replay {
		t.Fatalf("commit=%v replay=%v receipt=%+v", success, replayErr, receipt)
	}
}
