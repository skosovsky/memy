package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/skosovsky/memy"
)

// Worker processes due batches of any session. The application decides when to
// call it, how many copies run and what to do after an error.
type Worker[E, P, R, A any] struct {
	Journal   *Journal[E]
	Engine    *memy.Engine[P, R, A]
	Authority A
	Provider  string
	Purpose   string
	Window    Window
	Extractor memy.Extractor[Input[E], P, R]
}

// Step processes at most one batch and returns the IDs of its proposals. The
// position moves only after Extract has saved them. After a crash between the
// two steps the next call replays the same operation without the provider.
func (w Worker[E, P, R, A]) Step(ctx context.Context, s Session, now time.Time) ([]string, error) {
	batch, err := w.Journal.Next(ctx, s, w.Provider, w.Purpose, w.Window, now)
	if err != nil {
		return nil, err
	}
	ids, err := w.extract(ctx, batch)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, w.Journal.finish(ctx, batch, nil, false)
	}
	return ids, w.Journal.Finish(ctx, batch, ids)
}

func (w Worker[E, P, R, A]) extract(ctx context.Context, batch Batch[E]) ([]string, error) {
	check := &checked[E, P, R]{
		next: w.Extractor, session: batch.Session,
		claim: func(ctx context.Context) error { return w.Journal.claim(ctx, batch) },
		// Without new events nothing is asked, memy only checks the rights.
		nothing: len(batch.Input.New) == 0,
	}
	extract := func() ([]memy.Proposal[P, R], error) {
		return memy.Extract(ctx, w.Engine, w.Authority, batch.Session.Scope, batch.Job,
			batch.Input, memy.JSONCodec[Input[E]]{}, check)
	}
	proposals, err := extract()
	if check.nothing && errors.Is(err, memy.ErrMissingEvidence) {
		// memy refuses an empty answer before it looks at the rights again. The
		// second call checks them and finds the facts that another worker has
		// saved meanwhile. It does not ask the provider.
		proposals, err = extract()
	}
	if check.nothing && errors.Is(err, memy.ErrMissingEvidence) {
		return nil, nil // small talk is a result too
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(proposals))
	for _, proposal := range proposals {
		ids = append(ids, proposal.ID)
	}
	return ids, nil
}

// checked compares the sources of every suggestion with the batch. memy checks
// that a source exists, only the application knows what the provider has read.
type checked[E, P, R any] struct {
	next    memy.Extractor[Input[E], P, R]
	session Session
	claim   func(context.Context) error
	nothing bool
}

func (c *checked[E, P, R]) Extract(ctx context.Context, input Input[E]) ([]memy.Suggestion[P, R], error) {
	if c.nothing {
		return nil, nil
	}
	found, err := c.next.Extract(ctx, input)
	if err != nil {
		return nil, err
	}
	kept := make([]memy.Suggestion[P, R], 0, len(found))
	for _, suggestion := range found {
		fresh := false
		for _, source := range suggestion.Sources {
			isNew := c.contains(input.New, source)
			if !isNew && !c.contains(input.Earlier, source) {
				return nil, fmt.Errorf("source %q: %w", source.ID, errForeign)
			}
			fresh = fresh || isNew
		}
		// Without sources memy refuses the whole batch. A fact that rests only
		// on processed events belongs to an earlier batch.
		if fresh || len(suggestion.Sources) == 0 {
			kept = append(kept, suggestion)
		}
	}
	if c.nothing = len(kept) == 0; c.nothing {
		return nil, nil
	}
	return kept, c.claim(ctx)
}

func (c *checked[E, P, R]) contains(messages []Message[E], source memy.Source[R]) bool {
	return slices.ContainsFunc(messages, func(m Message[E]) bool {
		return c.session.SourceID(m.Key.ID) == source.ID && m.Key.Revision == source.Revision
	})
}
