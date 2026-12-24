// Package envelope turns a complete projected recall into JSON that can be
// stored and later revoked by any revision that it selects or omits.
//
// Revisions named only inside the evidence of a projection, in Related and
// Provenance.Lineage, are not separate dependencies: the copy follows the record
// that names them.
//
// The checks are structural. Authentication, the permitted purpose, the projector
// version, the origin of the bytes and the meaning of the output stay with the host.
package envelope

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/skosovsky/memy"
)

// Copy is a detached JSON body with every exact revision it depends on.
type Copy struct {
	Data    []byte
	Lineage []memy.RevisionRef
}

// PrepareJSON returns the exact [json.Marshal] body of a RecallProjected result
// and its dependencies: projections first, then omissions. It refuses a result
// without any selected or omitted revision, or one that ValidateJSON could not read back.
func PrepareJSON[O, R any](
	scope memy.Scope,
	result memy.ProjectedRecallResult[O, R],
	maxBytes int,
) (Copy, error) {
	if scope.Validate() != nil || maxBytes < 1 {
		return Copy{}, memy.ErrInvalid
	}
	lineage, err := inspect(scope, result)
	if err != nil {
		return Copy{}, err
	}
	// The strict codec refuses text that json.Marshal would silently replace.
	if _, err = (memy.JSONCodec[memy.ProjectedRecallResult[O, R]]{}).Encode(result); err != nil {
		return Copy{}, refuse(memy.ErrInvalid, err)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return Copy{}, refuse(memy.ErrInvalid, err)
	}
	if len(data) > maxBytes {
		return Copy{}, memy.ErrBudget
	}
	if _, err = ValidateJSON[O, R](scope, lineage, data, maxBytes); err != nil {
		return Copy{}, refuse(memy.ErrInvalid, err)
	}
	return Copy{Data: data, Lineage: lineage}, nil
}

// ValidateJSON decodes a stored body and requires lineage to be exactly the set
// of revisions in it. Scope and maxBytes come from the host, never from the copy.
// It does not change data, which remains the original to deliver.
//
// Every refusal matches one class: ErrInvalid for the call itself, ErrSchema,
// ErrBudget or ErrScopeViolation for the stored bytes.
func ValidateJSON[O, R any](
	scope memy.Scope,
	lineage []memy.RevisionRef,
	data []byte,
	maxBytes int,
) (memy.ProjectedRecallResult[O, R], error) {
	var none memy.ProjectedRecallResult[O, R]
	if scope.Validate() != nil || maxBytes < 1 {
		return none, memy.ErrInvalid
	}
	if len(data) > maxBytes {
		return none, memy.ErrBudget
	}
	if !exact(data) {
		return none, memy.ErrSchema
	}
	result, err := (memy.JSONCodec[memy.ProjectedRecallResult[O, R]]{}).Decode(data)
	if err != nil {
		return none, refuse(memy.ErrSchema, err)
	}
	if !whole(result, data) {
		return none, memy.ErrSchema
	}
	found, err := inspect(scope, result)
	if errors.Is(err, memy.ErrScopeViolation) {
		return none, err
	}
	if err != nil || !same(found, lineage) {
		return none, memy.ErrSchema
	}
	return result, nil
}

// refuse keeps the cause as text only. The codec reports ErrInvalid for damaged
// bytes, which here means a wrong call, and a host type may return any error.
func refuse(class, cause error) error {
	return fmt.Errorf("%w: %s", class, cause.Error())
}

// exact reports whether the envelope is what [json.Marshal] writes. This finds
// missing, repeated and differently spelled fields that a decoder would accept.
// The output and the source references keep their own bytes.
func exact(data []byte) bool {
	var raw memy.ProjectedRecallResult[json.RawMessage, json.RawMessage]
	if json.Unmarshal(data, &raw) != nil {
		return false
	}
	written, err := json.Marshal(raw)
	return err == nil && bytes.Equal(written, data)
}

// whole reports whether the typed value still holds everything in data. The
// decoder matches field names without case and fills absent ones with zero. Key
// order may differ if the host type is an interface.
func whole(value any, data []byte) bool {
	written, err := json.Marshal(value)
	if err != nil {
		return false
	}
	if bytes.Equal(written, data) {
		return true
	}
	codec := memy.JSONCodec[any]{}
	read, readErr := codec.Decode(written)
	stored, storedErr := codec.Decode(data)
	return readErr == nil && storedErr == nil && reflect.DeepEqual(read, stored)
}

// same compares sets. Found has no repeats, so equal sizes leave none in declared.
func same(found, declared []memy.RevisionRef) bool {
	if len(found) != len(declared) {
		return false
	}
	missing := make(map[memy.RevisionRef]bool, len(found))
	for _, ref := range found {
		missing[ref] = true
	}
	for _, ref := range declared {
		if !missing[ref] {
			return false
		}
		delete(missing, ref)
	}
	return true
}
