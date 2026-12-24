package memy_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/skosovsky/memy"
)

type receiptCorruptingSink struct {
	store      memy.Store
	scope      memy.Scope
	corruption string
}

func (*receiptCorruptingSink) Name() string { return "corrupting" }
func (s *receiptCorruptingSink) Purge(ctx context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	e := s.store.Update(ctx, s.scope, func(b memy.Bucket) error {
		xs, e := listEntries(b, "purge/")
		if e != nil {
			return e
		}
		v := xs[0]
		var x map[string]any
		if e = json.Unmarshal(v.Value.Data, &x); e != nil {
			return e
		}
		data := x["data"].(map[string]any)
		sinks := data["sinks"].([]any)
		switch s.corruption {
		case "duplicate":
			sinks[1].(map[string]any)["name"] = s.Name()
		case "add":
			data["sinks"] = append(sinks, map[string]any{"name": "extra", "acknowledged": false, "error_code": ""})
		case "reorder":
			sinks[0], sinks[1] = sinks[1], sinks[0]
		case "replace":
			sinks[0].(map[string]any)["name"] = "replacement"
		case "omit":
			data["sinks"] = sinks[:1]
		case "null":
			data["sinks"] = nil
		default:
			data["state"] = "complete"
			for _, sink := range sinks {
				sink.(map[string]any)["acknowledged"] = true
				sink.(map[string]any)["error_code"] = ""
			}
		}
		raw, _ := json.Marshal(x)
		_, e = b.Put(v.Key, v.Value.Version, raw)
		return e
	})
	return memy.PurgeAck{Sink: s.Name(), OperationID: batch.OperationID, Epoch: batch.Epoch, Chunk: batch.Chunk}, e
}
func TestPurgeRejectsCompletedReceiptDuringSinkCallback(t *testing.T) {
	assertPurgeRejectsCorruptReceipt(t, "memory", "complete")
}

func TestPurgeRejectsChangedParticipantDuringSinkCallback(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, kind := range []string{"replace", "omit", "null", "duplicate", "add"} {
			t.Run(backend+"/"+kind, func(t *testing.T) { assertPurgeRejectsCorruptReceipt(t, backend, kind) })
		}
	}
}

func assertPurgeRejectsCorruptReceipt(t *testing.T, backend, corruption string) {
	t.Helper()
	// Arrange: the privileged store corrupts the receipt during sink I/O.
	f, _, cache := withSinksStore(t, raceStore(t, backend))
	copySink := &countPurge{Sink: cache}
	f.config.Sinks = []memy.Sink{&receiptCorruptingSink{
		store: f.config.Store, scope: f.scope, corruption: corruption,
	}, copySink}
	var e error
	f.engine, e = memy.New(f.config)
	checkLifecycleFailuref(t, e != nil, "%v", e)
	seedCostCorpus(t, f, 1)
	q := memy.ForgetRequest{
		OperationID:   "round3",
		Selector:      memy.Selector{Kind: memy.SelectScope},
		Reason:        "review",
		PolicyVersion: "v1",
		Limit:         1,
		MaxBytes:      1 << 20,
	}
	var r memy.PurgeReceipt
	for range 100 {
		r, e = f.engine.Forget(t.Context(), f.actor, f.scope, "assist", q)
		checkLifecycleFailuref(t, e != nil, "%v", e)
		if r.State == memy.PurgePending {
			break
		}
	}
	// Act and assert: reject the inconsistent completion and retain the fence.
	r, e = f.engine.Forget(t.Context(), f.actor, f.scope, "assist", q)
	checkLifecycleFailuref(t, !errors.Is(e, memy.ErrSchema) || r.State == memy.PurgeComplete, "%v %v", r, e)
	// Reconstruct the engine without the registered callbacks. The durable
	// operation must still retain the original required participants.
	f.config.Sinks = nil
	f = reloadEngine(t, f)
	r, e = fullForget(t.Context(), f.engine, f.actor, f.scope, "assist", q)
	checkLifecycleFailuref(t, !errors.Is(e, memy.ErrSchema) || r.State == memy.PurgeComplete, "%v %v", r, e)
	checkLifecycleFailuref(t, copySink.calls.Load() != 0, "unexpected callback for the second participant")
	_, e = f.engine.Fence(t.Context(), f.actor, f.scope, "assist")
	checkLifecycleFailuref(t, !errors.Is(e, memy.ErrRevoked), "%v", e)
}

func TestPurgeFollowsReorderedNames(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			// Arrange. The first sink swaps the durable order before returning its ack.
			f, _, cache := withSinksStore(t, raceStore(t, backend))
			second := &countPurge{Sink: cache}
			first := &receiptCorruptingSink{store: f.config.Store, scope: f.scope, corruption: "reorder"}
			f.config.Sinks = []memy.Sink{first, second}
			f = reloadEngine(t, f)
			seedCostCorpus(t, f, 1)
			req := memy.ForgetRequest{
				OperationID:   "reordered",
				Selector:      memy.Selector{Kind: memy.SelectScope},
				Reason:        "erase",
				PolicyVersion: "v1",
				Limit:         256,
				MaxBytes:      1 << 20,
			}

			// Act. A positional lookup would skip the second sink.
			r, err := f.engine.Forget(t.Context(), f.actor, f.scope, "assist", req)

			// Assert.
			if err != nil || r.State != memy.PurgeComplete || second.calls.Load() != 1 ||
				r.Sinks[0].Name != second.Name() {
				t.Fatalf("receipt=%+v calls=%d err=%v", r, second.calls.Load(), err)
			}
		})
	}
}
