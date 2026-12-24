package reference

import "github.com/skosovsky/memy"

func validateWriteFence(fence memy.EpochFence) error {
	if fence.Epoch > memy.MaxVersion {
		return memy.ErrInvalid
	}
	return fence.Scope.Validate()
}

// A nil selection applies to the whole exact scope.
func purgeSelection(batch memy.PurgeBatch) map[string]bool {
	if batch.Selector.Kind == memy.SelectScope || batch.Selector.Kind == memy.SelectSubject {
		return nil
	}
	selected := make(map[string]bool, len(batch.Records))
	for _, id := range batch.Records {
		selected[id] = true
	}
	return selected
}
