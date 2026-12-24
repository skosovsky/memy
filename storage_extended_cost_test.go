package memy_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/internal/workcost"
	"github.com/skosovsky/memy/store/memory"
	"github.com/skosovsky/memy/store/sqlite"
)

func costAdapter(b testing.TB, adapter string) (memy.Store, string) {
	b.Helper()
	if adapter == "memory" {
		return memory.New(), ""
	}
	path := filepath.Join(b.TempDir(), "extended.db")
	s, err := sqlite.Open(context.Background(), path, sqlite.Options{})
	if err != nil {
		b.Fatal(err)
	}
	return s, path
}

// seedCostLineage adds canonical reconciliation lineage to two selected heads.
// Parents remain independent, so visited vertices/edges grow without inflating
// payload size or manufacturing an exponential transitive DAG.
func seedCostLineage(b testing.TB, f fixture, n int) {
	seedCostCorpus(b, f, n+2)
	err := f.config.Store.Update(context.Background(), f.scope, func(bucket memy.Bucket) error {
		refs := make([]memy.RevisionRef, 0, n)
		for i := range n {
			refs = append(
				refs,
				memy.RevisionRef{RecordID: fmt.Sprintf("cost-%d", i+2), Revision: 1},
			)
		}
		for _, id := range []string{"cost-0", "cost-1"} {
			if err := rewriteCostLineage(bucket, f.scope, id, refs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
}

func BenchmarkGrowingLineage(b *testing.B) {
	for _, adapter := range []string{"memory", "sqlite"} {
		for _, n := range []int{10, 100, 1000} {
			for _, op := range []string{"Get", "Recall", "Consolidate", "SourceForget", "Sweep"} {
				b.Run(fmt.Sprintf("%s/%d/%s", adapter, n, op), func(b *testing.B) {
					benchmarkLineageCase(b, adapter, n, op)
				})
			}
		}
	}
}

// Handle-cold is a fresh SQLite connection after close. The OS page cache is
// deliberately not flushed; this benchmark makes no disk-cold claim.
func BenchmarkSQLiteReopenGet(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			benchmarkSQLiteReopenCase(b, n)
		})
	}
}

func BenchmarkCallbackContention(b *testing.B) {
	for _, adapter := range []string{"memory", "sqlite"} {
		b.Run(adapter, func(b *testing.B) {
			benchmarkCallbackContentionCase(b, adapter)
		})
	}
}

func benchmarkLineageCase(b *testing.B, adapter string, n int, op string) {
	b.ReportAllocs()
	var docs, bytes, nodes, rows int64
	for range b.N {
		b.StopTimer()
		store, _ := costAdapter(b, adapter)
		f := newFixture(b, store)
		seedCostLineage(b, f, n)
		c := &workcost.Counters{}
		workcost.Start(c)
		b.StartTimer()
		err := runLineageCostOperation(b.Context(), b, f, n, op)
		b.StopTimer()
		workcost.Stop(c)
		if err != nil {
			b.Fatal(err)
		}
		docs += c.DecodedDocs.Load()
		bytes += c.DecodedBytes.Load()
		nodes += c.IndexNodes.Load()
		rows += c.SQLMetadataRows.Load() + c.SQLValueRows.Load()
		if err = store.Close(); err != nil {
			b.Fatal(err)
		}
	}
	for name, v := range map[string]int64{"decoded-docs/op": docs, "decoded-bytes/op": bytes, "index-nodes/op": nodes, "sql-returned-rows/op": rows} {
		b.ReportMetric(float64(v)/float64(b.N), name)
	}
}

func benchmarkSQLiteReopenCase(b *testing.B, n int) {
	b.ReportAllocs()
	b.StopTimer()
	store, path := costAdapter(b, "sqlite")
	f := newFixture(b, store)
	seedCostCorpus(b, f, n)
	if err := store.Close(); err != nil {
		b.Fatal(err)
	}
	for range b.N {
		reopened, err := sqlite.Open(context.Background(), path, sqlite.Options{})
		if err != nil {
			b.Fatal(err)
		}
		f.config.Store = reopened
		f.engine, err = memy.New(f.config)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		_, err = f.engine.Get(b.Context(), f.actor, f.scope, "cost-0", memy.ReadOptions{})
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		if err = reopened.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// One callback is held for 50ms and covers many writes to other scopes, each in a
// new scope. A store that blocked them would show the rest of the 50ms as latency.
func benchmarkCallbackContentionCase(b *testing.B, adapter string) {
	b.ReportAllocs()
	b.StopTimer()
	store, _ := costAdapter(b, adapter)
	f := newFixture(b, store)
	seedCostCorpus(b, f, 2)
	release, done := holdCallback(b, f)
	waits := make([]time.Duration, 0, b.N)
	for iteration := range b.N {
		select {
		case <-release:
			if err := <-done; err != nil {
				b.Fatal(err)
			}
			release, done = holdCallback(b, f)
		default:
		}
		b.StartTimer()
		started := time.Now()
		for _, subject := range []string{"B", "C"} {
			scope := f.scope
			scope.Subject = fmt.Sprintf("%s-%d", subject, iteration)
			err := store.Update(b.Context(), scope, func(bucket memy.Bucket) error {
				_, err := bucket.Put("write", 0, []byte("live"))
				return err
			})
			if err != nil {
				b.Fatal(err)
			}
		}
		waits = append(waits, time.Since(started))
		b.StopTimer()
	}
	if err := errors.Join(<-done, store.Close()); err != nil {
		b.Fatal(err)
	}
	slices.Sort(waits)
	b.ReportMetric(float64(waits[len(waits)/2]), "write-p50-ns")
	b.ReportMetric(float64(waits[(len(waits)-1)*95/100]), "write-p95-ns")
	b.ReportMetric(50000000, "held-callback-ns")
}

// holdCallback returns while a Recall waits inside its ranker. release is closed
// 50ms later, done receives the result of the Recall.
func holdCallback(b *testing.B, f fixture) (<-chan struct{}, <-chan error) {
	b.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := memy.Recall(
			b.Context(),
			f.engine,
			f.actor,
			f.scope,
			"fixed",
			costSearch{},
			heldRanker{entered, release},
			memy.RecallOptions{
				Search: memy.SearchOptions{MaxCandidates: memy.MaxSearchCandidates},
				Limit:  2,
			},
		)
		done <- err
	}()
	<-entered
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	return release, done
}

func runLineageCostOperation(ctx context.Context, b *testing.B, f fixture, n int, op string) error {
	var err error
	switch op {
	case "Get":
		_, err = f.engine.Get(ctx, f.actor, f.scope, "cost-0", memy.ReadOptions{})
	case "Recall":
		_, err = memy.Recall(
			ctx,
			f.engine,
			f.actor,
			f.scope,
			"fixed",
			costSearch{},
			memy.ScoreRanker[preference, sourceRef]{},
			memy.RecallOptions{
				Search: memy.SearchOptions{MaxCandidates: memy.MaxSearchCandidates},
				Limit:  2,
			},
		)
	case "Consolidate":
		req := consolidationRequest(
			[]memy.RevisionRef{
				{RecordID: "cost-0", Revision: 1},
				{RecordID: "cost-1", Revision: 1},
			},
			memy.ExactDedup,
		)
		req.Budget.InputBytes = 16 << 20
		req.Budget.OutputBytes = 16 << 20
		_, err = memy.Consolidate(ctx, f.engine, f.actor, f.scope, req, nil)
	case "SourceForget":
		var receipt memy.PurgeReceipt
		receipt, err = fullForget(
			ctx,
			f.engine,
			f.actor,
			f.scope,
			"assist",
			memy.ForgetRequest{
				OperationID:   "lineage-forget",
				Selector:      memy.Selector{Kind: memy.SelectSource, ID: f.source.ID},
				Reason:        "benchmark",
				PolicyVersion: "cost/v1",
			},
		)
		if err == nil &&
			(receipt.State != memy.PurgeComplete || len(receipt.Batch.Records) != n+2) {
			b.Fatal("incomplete lineage purge")
		}
	case "Sweep":
		_, err = fullSweep(ctx, f.engine, f.actor, f.scope, "assist", "lineage-sweep")
	}
	return err
}

func rewriteCostLineage(
	bucket memy.Bucket,
	scope memy.Scope,
	id string,
	refs []memy.RevisionRef,
) error {
	encodedID, _ := json.Marshal(id)
	hash := sha256.Sum256(encodedID)
	key := fmt.Sprintf("head/%x", hash)
	value, err := bucket.Get(key)
	if err != nil {
		return err
	}
	var envelope map[string]json.RawMessage
	if err = json.Unmarshal(value.Data, &envelope); err != nil {
		return err
	}
	var record map[string]json.RawMessage
	if err = json.Unmarshal(envelope["data"], &record); err != nil {
		return err
	}
	record["lineage"], _ = json.Marshal(refs)
	envelope["data"], _ = json.Marshal(record)
	encoded, _ := json.Marshal(envelope)
	for _, k := range []string{key, fmt.Sprintf("record/%x/%020d", hash, 1)} {
		v, err := bucket.Get(k)
		if err != nil {
			return err
		}
		if _, err = bucket.Put(k, v.Version, encoded); err != nil {
			return err
		}
	}
	if err := rewriteFixtureMemberships(bucket, scope, id, 1); err != nil {
		return err
	}
	return nil
}
