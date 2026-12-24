package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/skosovsky/memy"
)

// Reader is the host-owned checkpoint read/invalidation boundary.
type Reader interface {
	Load(context.Context, memy.Scope, string) (Artifact, error)
	Invalidate(context.Context, memy.Scope, string) error
}

// Decoder checks one representation that the host chose in advance. It receives
// its own copy of the stored bytes and the lineage bound to the checkpoint key.
// It must prove that the lineage is complete and must not call the engine. Bytes
// that can never be delivered are reported with ErrSchema, ErrBudget or
// ErrScopeViolation. Any other error is a failure of the decoder itself.
type Decoder[T any] func(scope memy.Scope, lineage []memy.RevisionRef, data []byte) (T, error)

// Delivery holds the original stored bytes and the value decoded from them.
type Delivery[T any] struct {
	Data  []byte
	Value T
}

// ReadValidated returns a checkpoint only if its bytes name exactly the declared
// lineage and that lineage passes the canonical gate. Scope and authority come
// from authentication, never the checkpoint payload. All checkpoint I/O and
// decoding finish before the gate. The final callback performs no external I/O
// and does not recursively enter the engine.
//
// A copy is deleted only for a reason that lies in the copy: its links, its bytes
// or a dependency that is no longer eligible. Every other failure, such as lost
// rights, pending maintenance or a closed store, withholds it and keeps it.
func ReadValidated[T, P, R, A any](
	ctx context.Context,
	s Reader,
	e *memy.Engine[P, R, A],
	authority A,
	scope memy.Scope,
	purpose, key string,
	decode Decoder[T],
) (Delivery[T], error) {
	var none Delivery[T]
	if decode == nil {
		return none, memy.ErrInvalid
	}
	a, err := s.Load(ctx, scope, key)
	if damaged(err) {
		return none, errors.Join(err, s.Invalidate(ctx, scope, key))
	}
	if err != nil {
		return none, err
	}
	a.Lineage = slices.Clone(a.Lineage)
	data := bytes.Clone(a.Data)
	expected, validation := Key(a)
	if validation != nil || expected != key || a.Scope != scope || len(data) == 0 {
		return none, errors.Join(memy.ErrSchema, s.Invalidate(ctx, scope, key))
	}
	value, err := decode(scope, slices.Clone(a.Lineage), bytes.Clone(data))
	if damaged(err) {
		return none, errors.Join(err, s.Invalidate(ctx, scope, key))
	}
	if err != nil {
		return none, err
	}
	err = gate(ctx, e, authority, scope, purpose, a.Lineage)
	if ineligible(err) {
		return none, errors.Join(err, s.Invalidate(ctx, scope, key))
	}
	if err != nil {
		return none, err
	}
	return Delivery[T]{Data: data, Value: value}, nil
}

// gateAttempts bounds the repeats caused by other revocations in the same scope.
const gateAttempts = 3

// errScopeMoved means that revocations outran every attempt to check the copy.
var errScopeMoved = errors.New("checkpoint: scope epoch keeps changing")

// gate checks the lineage in the current epoch. ErrStaleInput may only mean that
// another record was forgotten after Fence, so it counts once the epoch is stable.
func gate[P, R, A any](
	ctx context.Context,
	e *memy.Engine[P, R, A],
	authority A,
	scope memy.Scope,
	purpose string,
	lineage []memy.RevisionRef,
) error {
	fence, err := e.Fence(ctx, authority, scope, purpose)
	if err != nil {
		return err
	}
	for range gateAttempts {
		err = e.WithDerivedWrite(ctx, authority, fence, purpose, lineage, func(ctx context.Context) error {
			return ctx.Err()
		})
		if !errors.Is(err, memy.ErrStaleInput) {
			return err
		}
		current, fenceErr := e.Fence(ctx, authority, scope, purpose)
		if fenceErr != nil {
			return fenceErr
		}
		if current == fence {
			return err
		}
		fence = current
	}
	return errScopeMoved
}

// damaged reports a verdict about the stored bytes from the store or the decoder.
func damaged(err error) bool {
	return errors.Is(err, memy.ErrSchema) || errors.Is(err, memy.ErrBudget) || errors.Is(err, memy.ErrScopeViolation)
}

// ineligible reports that a dependency of the copy failed the canonical gate. The
// engine joins its verdict with the cause, so every cause must be a known one: a
// failed read, a canceled call or maintenance of the scope proves nothing.
func ineligible(err error) bool {
	//nolint:errorlint // the tree is walked to look at every cause, not at the first match
	switch wrapped := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		causes := wrapped.Unwrap()
		return len(causes) != 0 &&
			!slices.ContainsFunc(causes, func(cause error) bool { return !ineligible(cause) })
	case interface{ Unwrap() error }:
		return ineligible(wrapped.Unwrap())
	}
	return errors.Is(err, memy.ErrStaleInput) || errors.Is(err, memy.ErrRevoked) ||
		errors.Is(err, memy.ErrNotFound) || errors.Is(err, memy.ErrSourceUnavailable)
}
