package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

const (
	accountant = "accountant"
	reading    = "monthly report"
	rentRecord = "explanation/rent"
	oneCall    = 64
	purgeBytes = 64 << 20
)

// errAsk means that the prepared text answers an outdated state.
var errAsk = errors.New("history: ask for a clarification")

// Explanation is one version of the text about an expense. Amounts, currency
// and the calculation stay in the report of the application.
type Explanation struct {
	Expense string `json:"expense"`
	Reason  string `json:"reason"`
}

// Report is the reference to a stored snapshot of the report.
type Report struct {
	Name     string `json:"name"`
	Snapshot string `json:"snapshot"`
}

type explanationCodec struct{ memy.JSONCodec[Explanation] }

func (explanationCodec) Version() string { return "expense-explanation/v1" }

type reportCodec struct{ memy.JSONCodec[Report] }

func (reportCodec) Version() string { return "report-snapshot/v1" }

type (
	record = memy.Record[Explanation, Report]
	index  = reference.Index[string]
)

func newIndex() *index {
	return reference.NewIndex("search", func(query string, c memy.Candidate) bool { return c.RecordID == query })
}

// on is nine o'clock in the morning of a day written as 2026-12-31.
func on(day string) time.Time {
	at, _ := time.Parse(time.DateTime, day+" 09:00:00") // every day is a constant of this example
	return at
}

type host struct {
	engine  *memy.Engine[Explanation, Report, string]
	policy  *reference.Policy[string]
	sources *reference.Registry[Report]
	clock   *reference.Clock
	index   *index
	scope   memy.Scope
}

func newHost(store memy.Store) (host, error) {
	h := host{
		policy:  reference.NewPolicy(func(actor string) string { return actor }),
		sources: reference.NewRegistry(reportCodec{}),
		clock:   reference.NewClock(on("2026-12-01")),
		index:   newIndex(),
		scope:   memy.Scope{Tenant: "company", Namespace: "reports", Subject: "office"},
	}
	engine, err := memy.New(memy.Config[Explanation, Report, string]{
		Store:          store,
		Authority:      h.policy,
		Sources:        h.sources,
		Clock:          h.clock,
		Retention:      reference.Retain[Explanation]{Version: "retention/v1"},
		PayloadCodec:   explanationCodec{},
		ReferenceCodec: reportCodec{},
		Sinks:          []memy.Sink{h.index},
	})
	h.engine = engine
	h.allow("rights/v1")
	return h, err
}

func (h host) allow(version string) {
	h.policy.Grant(accountant, h.scope, version, memy.ActionRead, memy.ActionPropose,
		memy.ActionAccept, memy.ActionCommit, memy.ActionForget)
}

func snapshot(version string) memy.Source[Report] {
	return memy.Source[Report]{
		ID: "report/november/" + version, Revision: "1",
		Reference: Report{Name: "expenses of November", Snapshot: version},
	}
}

// draft is a prepared text. It remembers the revision that its author has seen.
// The id names all of this: an answer to errAsk is a new draft with a new id.
type draft struct {
	id       string
	version  string
	text     Explanation
	expected memy.Version
	written  time.Time
}

// publish writes the text only over the active revision that its author has seen.
// The author may have waited for days after preparing the draft. A disputed or
// withdrawn text is never replaced here, settling a dispute is another decision.
//
// Commit checks again rights, the snapshot of the draft and the number of the
// replaced revision. It does not check whether the replaced text is still readable: a
// dispute, a changed source or an expiry between check and Commit is not noticed.
//
// Any deletion in the scope makes unfinished proposals stale. The text of the
// author did not change, so publish starts again instead of asking.
func (h host) publish(ctx context.Context, d draft) error {
	for {
		before, err := h.engine.Fence(ctx, accountant, h.scope, reading)
		if err != nil {
			return err
		}
		done, err := h.check(ctx, d)
		if done {
			return nil
		}
		if err == nil {
			err = h.write(ctx, d, before.Epoch)
		}
		if errors.Is(err, memy.ErrStaleInput) {
			after, fenceErr := h.engine.Fence(ctx, accountant, h.scope, reading)
			if fenceErr != nil {
				return fenceErr
			}
			if after != before {
				continue
			}
		}
		return ask(err)
	}
}

// ask separates an outdated draft from a failure. A deletion in progress also
// answers ErrRevoked, but says nothing about the text: the caller waits for its end
// and sends the same draft again.
func ask(err error) error {
	if !known(err) {
		return err
	}
	for _, changed := range []error{
		memy.ErrNotFound, memy.ErrConflict, memy.ErrUnresolvedConflict, memy.ErrStaleInput, memy.ErrRevoked,
	} {
		if errors.Is(err, changed) {
			return errors.Join(errAsk, err)
		}
	}
	return err
}

// known looks at every cause: the engine joins its verdict with them. ErrConflict
// together with a failed read is a failure, nobody has changed the text.
func known(err error) bool {
	//nolint:errorlint // the tree is walked to look at every cause, not at the first match
	switch wrapped := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		return !slices.ContainsFunc(wrapped.Unwrap(), func(cause error) bool { return !known(cause) })
	case interface{ Unwrap() error }:
		return known(wrapped.Unwrap())
	}
	return slices.Contains([]error{
		memy.ErrNotFound, memy.ErrConflict, memy.ErrUnresolvedConflict, memy.ErrStaleInput, memy.ErrRevoked,
		memy.ErrSourceUnavailable,
	}, err)
}

// check reads the current text. It is true when that text already says the same
// about the same snapshot: a repeated call after a lost reply has nothing to do.
func (h host) check(ctx context.Context, d draft) (bool, error) {
	current, err := h.read(ctx, time.Time{}, time.Time{})
	if errors.Is(err, memy.ErrNotFound) && d.expected == 0 {
		return false, nil
	}
	return err == nil && current.Payload == d.text &&
		slices.Equal(current.Provenance.Sources, []memy.Source[Report]{snapshot(d.version)}), err
}

// write names its operations after the draft and the epoch: a proposal made before
// a deletion cannot be accepted after it.
func (h host) write(ctx context.Context, d draft, epoch memy.Version) error {
	operation := fmt.Sprintf("%s/%d", d.id, epoch)
	november := memy.Interval{Known: true, From: on("2026-11-01"), To: on("2026-12-01")}
	proposal, err := h.engine.Remember(ctx, accountant, h.scope, "remember-"+operation, reading,
		memy.Suggestion[Explanation, Report]{
			Payload:    d.text,
			Sources:    []memy.Source[Report]{snapshot(d.version)},
			Evidence:   "the accountant compared the snapshot with the invoices",
			Extractor:  "manual/v1",
			ObservedAt: d.written,
			Valid:      november,
		})
	if err != nil {
		return err
	}
	acceptance, err := h.engine.Accept(
		ctx, accountant, h.scope, proposal.ID, proposal.Digest, proposal.Revision, reading)
	if err != nil {
		return err
	}
	request := memy.CommitRequest{
		OperationID: "commit-" + operation, ProposalID: proposal.ID, Acceptance: acceptance,
		RecordID: rentRecord, Expected: d.expected,
		Reconcile: memy.Reconciliation{Mode: memy.Append, PolicyVersion: "explanations/v1", Basis: "first text"},
	}
	if d.expected != 0 {
		request.Reconcile.Mode, request.Reconcile.Basis = memy.Supersede, "the snapshot was corrected"
		request.Reconcile.Related = []memy.RevisionRef{{RecordID: rentRecord, Revision: d.expected}}
	}
	_, err = h.engine.Commit(ctx, accountant, h.scope, reading, request)
	return err
}

// put adds one exact revision to the search index.
func (h host) put(ctx context.Context, revision memy.Version) error {
	fence, err := h.engine.Fence(ctx, accountant, h.scope, reading)
	if err != nil {
		return err
	}
	if err = h.index.Stage(ctx, fence, memy.Candidate{RecordID: rentRecord, Revision: revision}); err != nil {
		return err
	}
	return h.index.Acknowledge(ctx, fence,
		memy.VisibilityToken{Scope: h.scope, RecordID: rentRecord, Revision: revision})
}

// recall finds only the revisions that the index knows. The index must keep the
// exact old revision to answer a question about the past.
func (h host) recall(ctx context.Context, period, known time.Time) ([]record, error) {
	found, err := memy.Recall(ctx, h.engine, accountant, h.scope, rentRecord, h.index,
		memy.ScoreRanker[Explanation, Report]{}, memy.RecallOptions{
			Read: dates(period, known), Search: memy.SearchOptions{MaxCandidates: oneCall}, Limit: oneCall,
		})
	if err != nil {
		return nil, err
	}
	records := make([]record, 0, len(found.Records))
	for _, r := range found.Records {
		records = append(records, r.Record)
	}
	return records, nil
}

// read asks two different questions at once: what was true in the period and
// what the application knew at the given moment.
func (h host) read(ctx context.Context, period, known time.Time) (record, error) {
	return h.engine.Get(ctx, accountant, h.scope, rentRecord, dates(period, known))
}

func dates(period, known time.Time) memy.ReadOptions {
	return memy.ReadOptions{Purpose: reading, ValidAsOf: period, RecordedAsOf: known}
}

// versions walks back from the newest readable version of a chain where every
// version superseded the previous one. Every step is a separate read with its own
// check of rights, and a write between two steps is possible: the result is a list
// of answers, not an atomic log. The dates of one record always differ. A disputed
// version is returned with its state. A version hidden inside the chain is an error.
// A newer version that is hidden now cannot be noticed by reading.
func (h host) versions(ctx context.Context) ([]record, error) {
	var found []record
	var known time.Time
	for {
		options := dates(time.Time{}, known)
		options.IncludeConflicts = true
		next, err := h.engine.Get(ctx, accountant, h.scope, rentRecord, options)
		if errors.Is(err, memy.ErrNotFound) && len(found) != 0 && found[len(found)-1].Revision == 1 {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
		found = append(found, next)
		known = next.RecordedAt.Add(-time.Nanosecond)
	}
}
