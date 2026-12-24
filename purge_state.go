package memy

import (
	"context"
	"errors"
	"slices"
)

const purgeUnsupported = "unsupported"

func (e *Engine[P, R, A]) readPurge(ctx context.Context, scope Scope, operationID string) (PurgeReceipt, error) {
	var receipt PurgeReceipt
	readErr := e.raw.FencedView(ctx, scope, func(b Bucket) error {
		state, _, err := loadPurgeAdvance(b, scope, operationID)
		receipt = state.receipt
		return err
	})
	return receipt, readErr
}

func validatePurgeBinding(receipt PurgeReceipt, scope Scope, operationID string) error {
	if receipt.Batch.Scope != scope || receipt.Batch.OperationID != operationID {
		return ErrSchema
	}
	return nil
}

func (e *Engine[P, R, A]) purgeSink(ctx context.Context, batch PurgeBatch, name string) SinkResult {
	result := SinkResult{Name: name, Acknowledged: false, ErrorCode: purgeUnsupported}
	for _, sink := range e.config.Sinks {
		if sink.Name() != name {
			continue
		}
		input := batch
		input.Records = slices.Clone(batch.Records)
		ack, purgeErr := sink.Purge(ctx, input)
		result.ErrorCode = coverageUnavailable
		result.Acknowledged = purgeErr == nil && ack.Sink == name && ack.OperationID == batch.OperationID &&
			ack.Epoch == batch.Epoch && ack.Chunk == batch.Chunk
		switch {
		case result.Acknowledged:
			result.ErrorCode = ""
		case purgeErr == nil:
			result.ErrorCode = "invalid_ack"
		case errors.Is(purgeErr, ErrUnsupported):
			result.ErrorCode = purgeUnsupported
		}
		return result
	}
	return result
}

// Reloading and merging acknowledgements preserves concurrent retries. External
// error strings are deliberately excluded from the durable content-free receipt.
func (e *Engine[P, R, A]) persistSinkResult(
	ctx context.Context,
	authority A,
	scope Scope,
	purpose, operationID string,
	chunk uint64,
	status SinkResult,
) (PurgeReceipt, bool, error) {
	decision, authErr := e.authorize(ctx, authority, scope, ActionForget, purpose)
	if authErr != nil {
		return PurgeReceipt{}, false, authErr
	}
	var receipt PurgeReceipt
	var saved bool
	updateErr := e.raw.Update(ctx, scope, func(b Bucket) error {
		state, _, readErr := loadPurgeAdvance(b, scope, operationID)
		if readErr != nil {
			return readErr
		}
		receipt = state.receipt
		if !receipt.awaitingChunk(chunk) {
			return nil
		}
		changed, err := mergeSinkResult(&receipt, status)
		if err != nil || !changed {
			return err
		}
		if receipt.State == PurgeComplete {
			if err := finishPurgeJob(b, &receipt); err != nil {
				return err
			}
		}
		if reauthErr := e.reauthorize(ctx, authority, scope, ActionForget, purpose, decision); reauthErr != nil {
			return reauthErr
		}
		if err := writeDocument(
			b,
			objectKey("purge", operationID),
			"purge",
			state.receiptVersion,
			receipt,
		); err != nil {
			return err
		}
		saved = true
		return nil
	})
	if updateErr != nil {
		return PurgeReceipt{}, false, updateErr
	}
	return receipt, saved, nil
}

func mergeSinkResult(receipt *PurgeReceipt, status SinkResult) (bool, error) {
	if len(receipt.Sinks) != 0 {
		index := sinkIndex(receipt.Sinks, status.Name)
		if index < 0 {
			return false, ErrSchema
		}
		if receipt.Sinks[index].Acknowledged {
			return false, nil
		}
		receipt.Sinks[index] = status
	}
	receipt.State = purgeSinkState(receipt.Sinks)
	return true, nil
}

func purgeSinkState(sinks []SinkResult) PurgeState {
	state := PurgeComplete
	for _, sink := range sinks {
		if sink.Acknowledged {
			continue
		}
		if sink.ErrorCode == purgeUnsupported || sink.ErrorCode == "invalid_ack" {
			return PurgeFailed
		}
		state = PurgePending
	}
	return state
}

func sinkIndex(sinks []SinkResult, name string) int {
	return slices.IndexFunc(sinks, func(s SinkResult) bool { return s.Name == name })
}

func samePurgeParticipants(sinks []SinkResult, names []string) bool {
	if len(sinks) != len(names) {
		return false
	}
	// Both lists have already passed uniqueness validation.
	required := make(map[string]bool, len(names))
	for _, name := range names {
		required[name] = true
	}
	for _, sink := range sinks {
		if !required[sink.Name] {
			return false
		}
	}
	return true
}
