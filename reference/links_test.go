package reference_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

// The files with links are an experiment: is a search over neighbour links worth
// a permanent adapter? The answer and the numbers are in examples/retrieval/README.md.

const (
	linkHops  = 2
	answerMax = 6
)

// question is about one party. words are matched by the ordinary search.
type question struct {
	party string
	words []string
}

// link leads from one party to another. path lists the exact records that prove
// it, a derived link has several of them.
type link struct {
	from, to string
	path     []entry
}

// entry remembers the epoch of its write: a deletion removes only older entries.
type entry struct {
	ref   memy.RevisionRef
	epoch memy.Version
}

// links is a managed derived index of one process.
type links struct {
	edges  map[memy.Scope][]link
	facts  map[memy.Scope]map[string][]entry
	epochs map[memy.Scope]memy.Version
	writes int
	// proves asks the canonical memory which records of the paths are still current.
	proves func(context.Context, memy.Scope, []memy.RevisionRef) (map[memy.RevisionRef]bool, error)
}

func newLinks() *links {
	return &links{
		edges:  make(map[memy.Scope][]link),
		facts:  make(map[memy.Scope]map[string][]entry),
		epochs: make(map[memy.Scope]memy.Version),
	}
}

func (*links) Name() string { return "links" }

func (*links) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, BoundedCandidates: true}
}

// add indexes one record and the links that it completes. Adding it again changes
// nothing, adding it in a newer epoch replaces the older entry.
func (l *links) add(fence memy.EpochFence, s statement, ref memy.RevisionRef) error {
	if fence.Epoch < l.epochs[fence.Scope] {
		return memy.ErrStaleInput
	}
	if s.Party == "" {
		return memy.ErrInvalid
	}
	at := entry{ref, fence.Epoch}
	if old, found := l.stored(fence.Scope, s.Party, ref); found {
		if old.epoch >= at.epoch {
			return nil
		}
		l.drop(fence.Scope, func(e entry) bool { return e == old })
	}
	if s.To == "" {
		if l.facts[fence.Scope] == nil {
			l.facts[fence.Scope] = make(map[string][]entry)
		}
		l.facts[fence.Scope][s.Party] = append(l.facts[fence.Scope][s.Party], at)
		l.writes++
		return nil
	}
	direct := link{from: s.Party, to: s.To, path: []entry{at}}
	added := []link{direct}
	for _, e := range l.edges[fence.Scope] {
		if len(e.path) != 1 {
			continue
		}
		if e.to == direct.from && e.from != direct.to {
			added = append(added, link{e.from, direct.to, []entry{e.path[0], at}})
		}
		if direct.to == e.from && direct.from != e.to {
			added = append(added, link{direct.from, e.to, []entry{at, e.path[0]}})
		}
	}
	l.edges[fence.Scope] = append(l.edges[fence.Scope], added...)
	l.writes += len(added)
	return nil
}

// stored returns the entry of the same record revision, if there is one.
func (l *links) stored(scope memy.Scope, party string, ref memy.RevisionRef) (entry, bool) {
	for _, at := range l.facts[scope][party] {
		if at.ref == ref {
			return at, true
		}
	}
	for _, e := range l.edges[scope] {
		if len(e.path) == 1 && e.path[0].ref == ref {
			return e.path[0], true
		}
	}
	return entry{}, false
}

// drop removes entries together with the links derived from them.
func (l *links) drop(scope memy.Scope, gone func(entry) bool) {
	l.edges[scope] = slices.DeleteFunc(l.edges[scope], func(e link) bool {
		return slices.ContainsFunc(e.path, gone)
	})
	for party, refs := range l.facts[scope] {
		l.facts[scope][party] = slices.DeleteFunc(refs, gone)
	}
}

// Search returns the records of the links and the facts at their ends, near first.
// A link counts only while every record of its path is current: the index may be
// older than a correction.
func (l *links) Search(
	ctx context.Context, scope memy.Scope, q question, options memy.SearchOptions,
) (memy.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return memy.SearchResult{}, err
	}
	if err := scope.Validate(); err != nil {
		return memy.SearchResult{}, err
	}
	if q.party == "" {
		return memy.SearchResult{}, memy.ErrInvalid
	}
	result := memy.SearchResult{Coverage: []memy.Coverage{{Backend: l.Name(), Status: "eventual"}}}
	near := l.near(scope, q.party)
	if len(near) == 0 {
		return result, nil
	}
	live, err := l.proves(ctx, scope, evidence(near))
	if err != nil {
		result.Coverage[0].Status = "unavailable"
		return result, err
	}
	seen := make(map[memy.RevisionRef]bool)
	for _, e := range near {
		if slices.ContainsFunc(e.path, func(at entry) bool { return !live[at.ref] }) {
			continue
		}
		for _, at := range slices.Concat(e.path, l.facts[scope][e.to]) {
			if seen[at.ref] {
				continue
			}
			if len(result.Candidates) == options.MaxCandidates {
				result.CandidatesTruncated = true
				return result, nil
			}
			seen[at.ref] = true
			result.Candidates = append(result.Candidates, memy.Candidate{
				RecordID: at.ref.RecordID, Revision: at.ref.Revision,
			})
		}
	}
	return result, nil
}

// evidence lists the records of all paths once.
func evidence(near []link) []memy.RevisionRef {
	var refs []memy.RevisionRef
	for _, e := range near {
		for _, at := range e.path {
			if !slices.Contains(refs, at.ref) {
				refs = append(refs, at.ref)
			}
		}
	}
	return refs
}

// near lists the links that start at the party, the shortest first.
func (l *links) near(scope memy.Scope, party string) []link {
	var all []link
	for hops := 1; hops <= linkHops; hops++ {
		for _, e := range l.edges[scope] {
			if e.from == party && len(e.path) == hops {
				all = append(all, e)
			}
		}
	}
	return all
}

func (l *links) Purge(_ context.Context, batch memy.PurgeBatch) (memy.PurgeAck, error) {
	l.epochs[batch.Scope] = max(l.epochs[batch.Scope], batch.Epoch)
	whole := batch.Selector.Kind == memy.SelectScope || batch.Selector.Kind == memy.SelectSubject
	l.drop(batch.Scope, func(at entry) bool {
		return at.epoch < batch.Epoch && (whole || slices.Contains(batch.Records, at.ref.RecordID))
	})
	return memy.PurgeAck{Sink: l.Name(), OperationID: batch.OperationID, Epoch: batch.Epoch, Chunk: batch.Chunk}, nil
}

// wordSearch ranks the texts of a fixture by the number of matched words.
type wordSearch struct {
	id    string
	scope memy.Scope
	texts map[string]string
	count func(question, string) int
}

func (wordSearch) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, BoundedCandidates: true}
}

func (w wordSearch) Search(
	_ context.Context, scope memy.Scope, q question, options memy.SearchOptions,
) (memy.SearchResult, error) {
	result := memy.SearchResult{Coverage: []memy.Coverage{{Backend: w.id, Status: "eventual"}}}
	if scope != w.scope {
		return result, nil
	}
	for id, text := range w.texts {
		if n := w.count(q, text); n > 0 {
			result.Candidates = append(result.Candidates, memy.Candidate{
				RecordID: id, Revision: 1, Score: memy.ScoreOf(float64(n)),
			})
		}
	}
	slices.SortFunc(result.Candidates, func(a, b memy.Candidate) int {
		return cmp.Or(a.Score.Compare(b.Score), strings.Compare(a.RecordID, b.RecordID))
	})
	if len(result.Candidates) > options.MaxCandidates {
		result.Candidates, result.CandidatesTruncated = result.Candidates[:options.MaxCandidates], true
	}
	return result, nil
}

type item struct {
	id   string
	fact statement
}

func parties() []item {
	return []item{
		{"alpha-owner", statement{"alpha", "beta", "alpha is owned by beta"}},
		{"alpha-trade", statement{"alpha", "", "alpha sells cement"}},
		{"alpha-rent", statement{"alpha", "delta", "alpha rents a warehouse from delta"}},
		{"beta-debt", statement{"beta", "", "beta has an unpaid court debt"}},
		{"beta-director", statement{"beta", "gamma", "the director of beta also runs gamma"}},
		{"beta-phone", statement{"beta", "", "beta changed its phone"}},
		{"delta-phone", statement{"delta", "", "delta changed its phone"}},
		{"gamma-closing", statement{"gamma", "", "gamma is in liquidation"}},
		{"omega-debt", statement{"omega", "", "omega has an unpaid court debt"}},
		{"omega-phone", statement{"omega", "", "omega changed its phone"}},
	}
}

type marked struct {
	name string
	q    question
	need []string
}

// questions are labelled by hand before the first run.
func questions() []marked {
	return []marked{
		{"own fact", question{"alpha", []string{"sells"}}, []string{"alpha-trade"}},
		{"debt of the owner", question{"alpha", []string{"owned", "debt"}}, []string{"alpha-owner", "beta-debt"}},
		{"risk two steps away", question{"alpha", []string{"director", "liquidation"}},
			[]string{"alpha-owner", "beta-director", "gamma-closing"}},
		{"related risk, other words", question{"alpha", []string{"insolvent", "partners"}},
			[]string{"alpha-owner", "beta-debt", "beta-director", "gamma-closing"}},
		{"party without links", question{"omega", []string{"phone"}}, []string{"omega-phone"}},
	}
}

// current reads the exact revisions through the canonical checks. A corrected,
// disputed, expired or withdrawn one is left out, a failure is returned.
func (s shelf) current(
	ctx context.Context,
	scope memy.Scope,
	refs []memy.RevisionRef,
) (map[memy.RevisionRef]bool, error) {
	result, err := memy.Recall(ctx, s.engine, reader, scope, refs, exact{}, memy.ScoreRanker[statement, string]{},
		memy.RecallOptions{
			Read: memy.ReadOptions{
				Purpose: "review",
			},
			Search: memy.SearchOptions{MaxCandidates: len(refs)},
			Limit:  len(refs),
		})
	if err != nil {
		return nil, err
	}
	live := make(map[memy.RevisionRef]bool, len(refs))
	for _, r := range result.Records {
		live[memy.RevisionRef{RecordID: r.Record.ID, Revision: r.Record.Revision}] = true
	}
	return live, nil
}

// exact returns the asked references themselves.
type exact struct{}

func (exact) Capabilities() memy.SearchCapabilities {
	return memy.SearchCapabilities{Scoped: true, BoundedCandidates: true}
}

func (exact) Search(
	_ context.Context, _ memy.Scope, refs []memy.RevisionRef, _ memy.SearchOptions,
) (memy.SearchResult, error) {
	result := memy.SearchResult{Coverage: []memy.Coverage{{Backend: "exact", Status: "ready"}}}
	for i, at := range refs {
		result.Candidates = append(result.Candidates, memy.Candidate{
			RecordID: at.RecordID, Revision: at.Revision, Signals: []memy.SearchSignal{{Backend: "exact", Rank: i + 1}},
		})
	}
	return result, nil
}

// bureau fills the canonical memory and the derived index.
func bureau(t testing.TB, items []item) (shelf, *links, reference.Composite[question], reference.Composite[question]) {
	t.Helper()
	index := newLinks()
	s := newShelf(t, index)
	index.proves = s.current
	texts := make(map[string]string, len(items))
	for _, i := range items {
		at := s.put(t, i.id, i.fact)
		texts[i.id] = i.fact.Text
		fence, err := s.engine.Fence(t.Context(), reader, s.scope, "review")
		if err != nil {
			t.Fatal(err)
		}
		if err = s.engine.WithDerivedWrite(t.Context(), reader, fence, "review", []memy.RevisionRef{at},
			func(context.Context) error { return index.add(fence, i.fact, at) }); err != nil {
			t.Fatal(err)
		}
	}
	words := reference.Backend[question]{
		ID: "words",
		Search: wordSearch{"words", s.scope, texts, func(q question, text string) int {
			n := 0
			for _, word := range q.words {
				if strings.Contains(text, word) {
					n++
				}
			}
			return n
		}},
	}
	names := reference.Backend[question]{
		ID: "names",
		Search: wordSearch{"names", s.scope, texts, func(q question, text string) int {
			return strings.Count(text, q.party)
		}},
	}
	fusion := reference.RRFConfig{K: 60}
	return s, index, reference.Composite[question]{Backends: []reference.Backend[question]{words, names}, RRF: fusion},
		reference.Composite[question]{
			Backends: []reference.Backend[question]{words, names, {ID: index.Name(), Search: index}}, RRF: fusion,
		}
}

// score counts required facts, other delivered records and those of them that
// came from the links.
type score struct{ found, needed, extra, viaLinks int }

func measureAnswers(
	t *testing.T, s shelf, search memy.Search[question], limit uint64,
) (map[string]score, score) {
	t.Helper()
	all, total := make(map[string]score), score{}
	for _, m := range questions() {
		result, err := recall(t.Context(), s, m.q, search, memy.ScoreRanker[statement, string]{}, answerMax, limit)
		if err != nil {
			t.Fatal(err)
		}
		one := score{needed: len(m.need)}
		for _, p := range result.Projections {
			if slices.Contains(m.need, p.RecordID) {
				one.found++
			} else {
				one.extra++
				if slices.ContainsFunc(
					p.Retrieval.Signals,
					func(v memy.SearchSignal) bool { return v.Backend == "links" },
				) {
					one.viaLinks++
				}
			}
			// Every answer is an exact canonical revision with its source.
			if p.Revision != 1 || len(p.Provenance.Sources) != 1 || p.Provenance.Sources[0].ID != "source-"+p.RecordID {
				t.Fatalf("%+v", p)
			}
		}
		all[m.name] = one
		total = score{
			total.found + one.found,
			total.needed + one.needed,
			total.extra + one.extra,
			total.viaLinks + one.viaLinks,
		}
	}
	return all, total
}

func TestLinksAgainstFusion(t *testing.T) {
	// Arrange: the README quotes these numbers.
	s, index, plain, linked := bureau(t, parties())
	for _, c := range []struct {
		limit         uint64
		plain, linked score
	}{
		{2500, score{6, 11, 4, 0}, score{4, 11, 2, 1}},
		{1 << 14, score{8, 11, 12, 0}, score{9, 11, 19, 12}},
	} {
		// Act.
		before, totalBefore := measureAnswers(t, s, plain, c.limit)
		after, totalAfter := measureAnswers(t, s, linked, c.limit)
		// Assert.
		if totalBefore != c.plain || totalAfter != c.linked {
			t.Fatalf("limit %d\n plain %+v %+v\nlinked %+v %+v", c.limit, totalBefore, before, totalAfter, after)
		}
	}
	if index.writes != 11 {
		t.Fatalf("%d index entries", index.writes)
	}
}

func ids(result found) []string {
	all := make([]string, 0, len(result.Projections))
	for _, p := range result.Projections {
		all = append(all, p.RecordID)
	}
	slices.Sort(all)
	return all
}

func TestLinksDisappearWithTheirSource(t *testing.T) {
	// Arrange.
	s, index, _, _ := bureau(t, parties())
	only := onlyLinks(index)
	ask := func() []string {
		result, err := recall(
			t.Context(), s, question{party: "alpha"}, only, memy.ScoreRanker[statement, string]{}, 10, 1<<14)
		if err != nil {
			t.Fatal(err)
		}
		return ids(result)
	}
	if got := ask(); !slices.Equal(got, []string{
		"alpha-owner", "alpha-rent", "beta-debt", "beta-director", "beta-phone", "delta-phone", "gamma-closing",
	}) {
		t.Fatal(got)
	}
	late, err := s.engine.Fence(t.Context(), reader, s.scope, "review")
	if err != nil {
		t.Fatal(err)
	}
	// Act: the document about the owner is withdrawn.
	s.forget(t, "source-alpha-owner")
	// Assert: the derived link to gamma went away together with the direct one.
	if got := ask(); !slices.Equal(got, []string{"alpha-rent", "delta-phone"}) {
		t.Fatal(got)
	}
	for _, e := range index.edges[s.scope] {
		if slices.ContainsFunc(e.path, func(at entry) bool { return at.ref == ref("alpha-owner") }) {
			t.Fatalf("%+v", e)
		}
	}
	// The facts of the other parties are independent and stay.
	if _, err = s.engine.Get(
		t.Context(), reader, s.scope, "beta-debt", memy.ReadOptions{Purpose: "review"}); err != nil {
		t.Fatal(err)
	}
	// A late update cannot restore the link.
	err = s.engine.WithDerivedWrite(t.Context(), reader, late, "review", []memy.RevisionRef{ref("beta-debt")},
		func(context.Context) error { return index.add(late, parties()[0].fact, ref("alpha-owner")) })
	direct := index.add(late, parties()[0].fact, ref("alpha-owner"))
	if !errors.Is(err, memy.ErrStaleInput) || !errors.Is(direct, memy.ErrStaleInput) || len(ask()) != 2 {
		t.Fatalf("late update: %v", err)
	}
}

// TestCorrectedLinkIsNotFollowed corrects a document and leaves the index behind.
func TestCorrectedLinkIsNotFollowed(t *testing.T) {
	for name, c := range map[string]struct {
		id   string
		text statement
		want string
	}{
		"first record of the path": {
			"alpha-owner", statement{"alpha", "omega", "alpha is owned by omega"}, "alpha-rent delta-phone",
		},
		"second record of the path": {
			"beta-director", statement{"beta", "omega", "the director of beta also runs omega"},
			"alpha-owner alpha-rent beta-debt beta-phone delta-phone",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange.
			s, index, _, _ := bureau(t, parties())
			ask := func() string {
				result, err := recall(
					t.Context(),
					s,
					question{party: "alpha"},
					onlyLinks(index),
					memy.ScoreRanker[statement, string]{},
					10,
					1<<14,
				)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Join(ids(result), " ")
			}
			if got := ask(); !strings.Contains(got, "gamma-closing") {
				t.Fatal(got)
			}
			// Act.
			s.correct(t, c.id, c.text)
			// Assert: no answer comes from a link that the memory does not confirm any more.
			if got := ask(); got != c.want {
				t.Fatal(got)
			}
		})
	}
}

// TestUnprovenLinkIsAnError keeps a failure of the canonical check apart from an empty answer.
func TestUnprovenLinkIsAnError(t *testing.T) {
	// Arrange: the link depends on an extract whose record cannot be read.
	index := newLinks()
	store := &damaged{Store: memory.New()}
	s := openShelf(t, store, index)
	index.proves = s.current
	extract := s.put(t, "extract", statement{Party: "alpha", Text: "an extract from the register"})
	owner := parties()[0]
	at := s.write(t, owner.id, owner.id, owner.fact, 0, extract)
	if err := index.add(memy.EpochFence{Scope: s.scope}, owner.fact, at); err != nil {
		t.Fatal(err)
	}
	ask := func() (found, error) {
		return recall(
			t.Context(),
			s,
			question{party: "alpha"},
			onlyLinks(index),
			memy.ScoreRanker[statement, string]{},
			10,
			1<<14,
		)
	}
	if result, err := ask(); err != nil || len(result.Projections) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	// Act.
	store.broken = "head/"
	_, failed := ask()
	store.broken = ""
	s.policy.Grant(reader, s.scope, "rights/v2")
	_, denied := index.Search(t.Context(), s.scope, question{party: "alpha"}, memy.SearchOptions{MaxCandidates: 10})
	// Assert.
	if !errors.Is(failed, errDisk) || !errors.Is(denied, memy.ErrUnauthorized) {
		t.Fatal(failed, denied)
	}
}

func onlyLinks(index *links) reference.Composite[question] {
	return reference.Composite[question]{
		Backends: []reference.Backend[question]{{ID: index.Name(), Search: index}}, RRF: reference.RRFConfig{K: 60},
	}
}

var errDisk = errors.New("disk failure")

// damaged fails to read the documents whose keys start with broken.
type damaged struct {
	memy.Store

	broken string
}

func (d *damaged) FencedView(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	return d.Store.FencedView(ctx, scope, func(b memy.Bucket) error { return fn(damagedBucket{b, d.broken}) })
}

func (d *damaged) View(ctx context.Context, scope memy.Scope, fn func(memy.Bucket) error) error {
	return d.Store.View(ctx, scope, func(b memy.Bucket) error { return fn(damagedBucket{b, d.broken}) })
}

type damagedBucket struct {
	memy.Bucket

	broken string
}

func (b damagedBucket) Get(key string) (memy.Value, error) {
	if b.broken != "" && strings.HasPrefix(key, b.broken) {
		return memy.Value{}, errDisk
	}
	return b.Bucket.Get(key)
}

// TestLateDeletionKeepsNewerLinks repeats an old deletion after a newer write.
func TestLateDeletionKeepsNewerLinks(t *testing.T) {
	scope := memy.Scope{Tenant: "bureau", Namespace: "parties", Subject: "case-1"}
	for name, selector := range map[string]memy.Selector{
		"record": {Kind: memy.SelectRecord, ID: "alpha-owner"}, "scope": {Kind: memy.SelectScope},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange: a link of the first epoch, its deletion and a permitted new write.
			index := newLinks()
			owner := parties()[0]
			deletion := memy.PurgeBatch{Scope: scope, Epoch: 2, Selector: selector, Records: []string{owner.id}}
			for _, step := range []struct {
				epoch memy.Version
				purge bool
				want  int
			}{{1, false, 1}, {0, true, 0}, {2, false, 1}, {2, false, 1}, {0, true, 1}} {
				// Act.
				var err error
				if step.purge {
					_, err = index.Purge(t.Context(), deletion)
				} else {
					err = index.add(memy.EpochFence{Scope: scope, Epoch: step.epoch}, owner.fact, ref(owner.id))
				}
				// Assert.
				if got := len(index.near(scope, "alpha")); err != nil || got != step.want {
					t.Fatalf("%+v: %d records, %v", step, got, err)
				}
			}
			if index.writes != 2 {
				t.Fatalf("a repeated write added an entry: %d", index.writes)
			}
		})
	}
}

// TestLinksWrittenAgain repeats every write in the next epoch of the scope.
func TestLinksWrittenAgain(t *testing.T) {
	// Arrange.
	scope := memy.Scope{Tenant: "bureau", Namespace: "parties", Subject: "case-1"}
	index := newLinks()
	write := func(epoch memy.Version) {
		for _, i := range parties() {
			if err := index.add(memy.EpochFence{Scope: scope, Epoch: epoch}, i.fact, ref(i.id)); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(1)
	links, near := len(index.edges[scope]), len(index.near(scope, "alpha"))
	// Act: a late write of the older epoch and a late deletion change nothing.
	write(2)
	if got := len(index.edges[scope]); got != links {
		t.Fatalf("%d links before, %d after", links, got)
	}
	write(1)
	if _, err := index.Purge(t.Context(), memy.PurgeBatch{
		Scope: scope, Epoch: 2, Selector: memy.Selector{Kind: memy.SelectScope},
	}); err != nil {
		t.Fatal(err)
	}
	// Assert.
	if got := len(index.edges[scope]); got != links || len(index.near(scope, "alpha")) != near || near == 0 {
		t.Fatalf("%d links before, %d after", links, got)
	}
	if got := len(index.facts[scope]["beta"]); got != 2 {
		t.Fatalf("%d facts", got)
	}
}

func TestLinksKeepGroupsApart(t *testing.T) {
	// Arrange.
	s, index, _, _ := bureau(t, parties())
	options := memy.SearchOptions{MaxCandidates: 10}
	foreign := s.scope
	foreign.Subject = "case-2"
	// Act.
	_, empty := index.Search(t.Context(), memy.Scope{}, question{party: "alpha"}, options)
	_, nobody := index.Search(t.Context(), s.scope, question{}, options)
	other, err := index.Search(t.Context(), foreign, question{party: "alpha"}, options)
	stranger := s
	stranger.scope = foreign
	_, denied := recall(
		t.Context(),
		stranger,
		question{party: "alpha"},
		index,
		memy.ScoreRanker[statement, string]{},
		10,
		1<<14,
	)
	// Assert.
	if !errors.Is(empty, memy.ErrInvalid) || !errors.Is(nobody, memy.ErrInvalid) || err != nil ||
		len(other.Candidates) != 0 || !errors.Is(denied, memy.ErrUnauthorized) {
		t.Fatalf("%v %v %v %+v %v", empty, nobody, err, other, denied)
	}
}

// chain has size parties, each owned by the next one, with two facts per party.
func chain(size int) []item {
	var all []item
	for i := range size {
		name, next := fmt.Sprintf("party%03d", i), fmt.Sprintf("party%03d", (i+1)%size)
		all = append(all, item{name + "-owner", statement{name, next, name + " is owned by " + next}},
			item{name + "-debt", statement{name, "", name + " has a debt"}},
			item{name + "-phone", statement{name, "", name + " changed its phone"}})
	}
	return all
}

func BenchmarkLinks(b *testing.B) {
	s, _, plain, linked := bureau(b, chain(100))
	q := question{"party050", []string{"debt"}}
	for name, search := range map[string]memy.Search[question]{"search/plain": plain, "search/linked": linked} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := search.Search(b.Context(), s.scope, q, memy.SearchOptions{MaxCandidates: 10}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("update", func(b *testing.B) {
		for b.Loop() {
			fresh := newLinks()
			for _, i := range chain(100) {
				if err := fresh.add(memy.EpochFence{Scope: s.scope}, i.fact, ref(i.id)); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}

func BenchmarkLinksPurge(b *testing.B) {
	s, index, _, _ := bureau(b, chain(100))
	batch := memy.PurgeBatch{
		Scope: s.scope, Epoch: ^memy.Version(0),
		Selector: memy.Selector{Kind: memy.SelectRecord}, Records: []string{"party050-owner"},
	}
	for b.Loop() {
		b.StopTimer()
		copied := newLinks()
		copied.edges[s.scope] = slices.Clone(index.edges[s.scope])
		copied.facts[s.scope] = map[string][]entry{
			"party050": slices.Clone(index.facts[s.scope]["party050"]),
		}
		b.StartTimer()
		if _, err := copied.Purge(b.Context(), batch); err != nil {
			b.Fatal(err)
		}
	}
}
