package checkpoint

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/skosovsky/memy"
)

func TestDispatchRequiresExplicitMutationEpoch(t *testing.T) {
	for _, kind := range []string{opPut, opPurge} {
		t.Run(kind, func(t *testing.T) {
			// Arrange: decode a request in which no write epoch was supplied.
			input := request{Operation: kind}

			// Act: dispatch with no persistence service available.
			result, err := dispatch(t.Context(), nil, input)

			// Assert: validation rejects it before invoking the store.
			if !errors.Is(err, memy.ErrInvalid) || result.Key != "" || result.Ack != (memy.PurgeAck{}) {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestPurgeJSONIdentity(t *testing.T) {
	// Arrange
	epoch := memy.MaxVersion
	input := request{
		Operation: opPurge, Epoch: &epoch, OperationID: "отзыв🌱",
		Scope:        memy.Scope{Tenant: "α", Namespace: "β", Subject: "γ"},
		SelectorKind: memy.SelectSource, SelectorID: "é",
		Records: []string{"é", "e\u0301", "�"}, Chunk: uint64(memy.MaxVersion),
	}
	reply := response{Ack: memy.PurgeAck{
		Sink: "копия", OperationID: input.OperationID, Epoch: epoch, Chunk: input.Chunk,
	}}

	// Act
	got := roundTripJSON(t, input)
	received := roundTripJSON(t, reply)

	// Assert
	if !reflect.DeepEqual(got, input) || received.Ack != reply.Ack {
		t.Fatalf("request=%+v ack=%+v", got, received.Ack)
	}
}

func roundTripJSON[T any](t *testing.T, value T) T {
	t.Helper()
	codec := memy.JSONCodec[T]{}
	raw, err := codec.Encode(value)
	if err != nil {
		t.Fatal(err)
	}
	result, err := codec.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPurgeJSONRejectsInvalidIdentity(t *testing.T) {
	// Arrange
	input := request{Operation: opPurge, Records: []string{"\xff"}}
	reply := []byte(`{"ack":{"operation_id":"\ud800"}}`)

	// Act
	raw, encodeErr := (memy.JSONCodec[request]{}).Encode(input)
	got, decodeErr := (memy.JSONCodec[response]{}).Decode(reply)

	// Assert
	if !errors.Is(encodeErr, memy.ErrInvalid) || len(raw) != 0 ||
		!errors.Is(decodeErr, memy.ErrInvalid) || got.Ack != (memy.PurgeAck{}) {
		t.Fatalf("encode=%v decode=%v ack=%+v", encodeErr, decodeErr, got.Ack)
	}
}

// The service confirms the key that the client declared, so it must be the real one.
func TestServiceRefusesWriteUnderOtherKey(t *testing.T) {
	// Arrange
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "copies.db"), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	epoch := memy.Version(0)
	input := request{Operation: opPut, Epoch: &epoch, Scope: memy.Scope{Tenant: "t", Namespace: "n", Subject: "s"}}
	input.Artifact = Artifact{
		Scope: input.Scope, Handle: "copy", Data: []byte("body"),
		Lineage: []memy.RevisionRef{{RecordID: "a", Revision: 1}},
	}
	key, err := Key(input.Artifact)
	if err != nil {
		t.Fatal(err)
	}
	for _, declared := range []string{"", "other"} {
		// Act
		input.Key = declared
		_, putErr := dispatch(t.Context(), store, input)
		_, loadErr := store.Load(t.Context(), input.Scope, key)
		// Assert
		if !errors.Is(putErr, memy.ErrInvalid) || !errors.Is(loadErr, memy.ErrNotFound) {
			t.Fatalf("declared=%q put=%v load=%v", declared, putErr, loadErr)
		}
	}
}
