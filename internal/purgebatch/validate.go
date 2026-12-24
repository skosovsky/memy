package purgebatch

import "github.com/skosovsky/memy"

// Validate checks the receiver contract for a dispatched purge chunk.
func Validate(batch memy.PurgeBatch) error {
	if err := batch.Scope.Validate(); err != nil {
		return err
	}
	if batch.Epoch == 0 || batch.Epoch > memy.MaxVersion || batch.Chunk == 0 || batch.Chunk > uint64(memy.MaxVersion) ||
		!ValidID(batch.OperationID) || len(batch.Records) > 1024 {
		return memy.ErrInvalid
	}
	for _, record := range batch.Records {
		if !ValidID(record) {
			return memy.ErrInvalid
		}
	}
	return validateSelector(batch.Scope, batch.Selector)
}

func validateSelector(scope memy.Scope, selector memy.Selector) error {
	switch selector.Kind {
	case memy.SelectScope:
		if selector.ID != "" {
			return memy.ErrInvalid
		}
	case memy.SelectSubject:
		if selector.ID != scope.Subject {
			return memy.ErrScopeViolation
		}
	case memy.SelectRecord, memy.SelectSource:
		if !ValidID(selector.ID) {
			return memy.ErrInvalid
		}
	default:
		return memy.ErrInvalid
	}
	return nil
}

// ValidID applies the canonical identifier rules to sink and batch names.
func ValidID(id string) bool { return (memy.RevisionRef{RecordID: id, Revision: 1}).Validate() == nil }
