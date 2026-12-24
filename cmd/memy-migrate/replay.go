package main

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The replay looks for one order of writes that leaves exactly the stored
// database. The other checks compare rows with each other, the replay proves
// that they can all hold at once. It covers scopes with few erased rows. Larger
// ones, and searches over the budget, rely on the other checks alone.
const (
	replayedRows   = 16
	replayedCopies = 100000
	replayedWrites = 100
	// One bit of a state remembers each cleanup mark.
	replayedMarks = 8
	replayedLifts = 32
)

type replay struct {
	l       *timeline
	slots   []slot
	owners  []owner
	origins []source
	jobs    []passJob
	steps   []step
	seen    []decision
	ends    []death
	groups  []extraction
	// When the surviving inputs of proposals were active.
	available map[string][]span
	// Withdrawn selectors that were lifted or withdrawn again, and the epochs of
	// all others.
	lifted []selector
	fixed  map[string]uint64
	clock  time.Time
	// Policy versions of surviving commits.
	policies map[string]uint32
	// Surviving records that erased revisions depend on.
	inputs []string
	// Which revisions and inputs a record of each proposal could depend on.
	wanted [][]bool
	// Copies of a state made so far.
	copies int
}

// slot is one erased record revision.
type slot struct {
	owner int
	// Inputs among erased records, and the hashed IDs of surviving ones.
	erased  []int
	live    []string
	lineage map[string]bool
	sources string
	// Changes by any decision, and the index of its own known decision or -1.
	changes byte
	seen    int
	// Its place among all of them, from 1.
	tag byte
}

// owner is an erased record. Its own decisions did not write its head.
type owner struct {
	slots []int
	epoch uint64
	op    string
	own   byte
}

// source is an erased proposal.
type source struct {
	id string
	// What is known of each revision, by number.
	stages   map[uint64]stage
	epochs   map[uint64]uint64
	last     byte
	accepted uint32
	marks    []string
	// The Extract that created it or -1.
	group int
	// The last step that can erase it.
	end int
}

// extraction lists proposals of one Extract, and the surviving input revisions
// and the sources of all of them.
type extraction struct {
	members                 []int
	partners, live, sources []string
	// The first time after which a later revision or a commit was too late.
	until time.Time
}

// selector is a source, a subject or the whole scope.
type selector struct {
	id string
	// Whether it is withdrawn in the stored database, and how often it was lifted.
	withdrawn bool
	lifts     byte
}

type passJob struct {
	// The records that it read before its own withdrawals erased them.
	version, owned, epoch, read uint64
	after                       string
	// The erased proposal of the last position or -1.
	at int
}

// decision is an erased commit with a known time.
type decision struct {
	at    time.Time
	slot  int
	state string
}

type death struct {
	at time.Time
	id string
}

type stepKind int

const (
	stepCommit stepKind = iota
	stepForget
	stepReadmit
	stepSweep
)

// step is a write whose place among the other certain ones is known.
type step struct {
	kind stepKind
	at   time.Time
	// The epoch after the step.
	epoch uint64
	// References of a surviving commit to erased revisions, and its proposal.
	refs     []touch
	origin   int
	revision byte
	policy   string
	// Its Extract or -1, its sources and its record.
	group   int
	sources []string
	record  string
	// Whether a proposal survives from the epoch of this step, and its sources.
	proposed bool
	needs    []string
	// The withdrawal, the calls of its cleanup besides proposals, and whether a
	// Sweep started it.
	forget        *withdrawal
	version, base uint64
	owned         bool
	// Surviving rows before the step, and the last of the proposal keys.
	records, proposals uint64
	last               string
	// A commit that shares nothing with erased rows. Writes before it are the
	// same as writes after it.
	quiet bool
}

type touch struct {
	slot int
	mode string
}

// Bits of a slot and of an origin.
const (
	bitStored byte = 1 << iota
	bitInactive
	bitClosed
	bitErased
)

const (
	bitFresh byte = 1 << iota
	bitCommitted
	bitGone
	// Stored in the current epoch.
	bitNew
)

// position is one state of the search.
type position struct {
	step, seen, ticks int
	at                time.Time
	slots, left, own  []byte
	// Revision, bits, approvals in use and the marks that its records explain.
	revision, bits, used, marked []byte
	// The marks that its content explains, and those that unknown content of the
	// last revision could still explain.
	content, near []byte
	// The same for the next revision, which could be stored since its last use.
	window []byte
	// The policy of the last approval in use, a record whose inputs are those of
	// the last revision, and all records that came from it.
	policy, exact, made []byte
	// What was active when unknown content was stored, and still is.
	held []byte
	// Selectors in force, and how often they are still lifted.
	lifted, lifts []byte
	jobs          []byte
}

func (p *position) parts() []*[]byte {
	return []*[]byte{
		&p.slots, &p.left, &p.own, &p.revision, &p.bits, &p.used, &p.marked, &p.content, &p.near, &p.window, &p.policy,
		&p.exact, &p.made, &p.held, &p.lifted, &p.lifts, &p.jobs,
	}
}

func (r *replay) clone(p *position) *position {
	r.copies++
	next := *p
	for _, b := range next.parts() {
		*b = bytes.Clone(*b)
	}
	return &next
}

func (p *position) key() string {
	var k strings.Builder
	for _, n := range []int{p.step, p.seen, p.ticks} {
		k.WriteString(strconv.Itoa(n) + "/")
	}
	for _, b := range p.parts() {
		k.Write(*b)
	}
	return k.String()
}

// replayed reports whether some order of writes explains the scope.
func (i *inventory) replayed(l *timeline) bool {
	rows := uint64(len(l.swept))
	for _, r := range l.relics {
		rows += r.revisions
	}
	for id := range l.retired {
		rows += uint64(len(l.spans[id]))
	}
	if rows > replayedRows || rows == 0 {
		return true
	}
	r, valid := i.newReplay(l)
	if !valid {
		return true
	}
	seen := map[string]bool{}
	open := []*position{r.start()}
	for len(open) > 0 {
		p := open[len(open)-1]
		open = open[:len(open)-1]
		k := p.key()
		if seen[k] {
			continue
		}
		seen[k] = true
		if r.spent() || (p.step == len(r.steps) && r.finished(p)) {
			return true
		}
		open = append(open, slices.DeleteFunc(r.next(p), r.hopeless)...)
	}
	return r.spent()
}

// spent reports that the search is too large. Its loops stop then.
func (r *replay) spent() bool { return r.copies > replayedCopies }

func (r *replay) start() *position {
	origins := len(r.origins)
	row := func() []byte { return make([]byte, origins) }
	p := &position{
		step:     0,
		seen:     0,
		ticks:    0,
		at:       time.Time{},
		slots:    make([]byte, len(r.slots)),
		left:     nil,
		own:      nil,
		revision: row(),
		bits:     row(),
		used:     make([]byte, origins*wide),
		marked:   row(),
		content:  row(),
		near:     row(),
		window:   row(),
		policy:   make([]byte, origins*wide),
		exact:    row(),
		made:     make([]byte, origins*len(r.slots)),
		held:     make([]byte, origins*r.width()),
		lifted:   make([]byte, len(r.lifted)),
		lifts:    nil,
		jobs:     make([]byte, len(r.jobs)),
	}
	for _, s := range r.slots {
		p.left = append(p.left, s.changes)
	}
	for _, o := range r.owners {
		p.own = append(p.own, o.own)
	}
	for _, sel := range r.lifted {
		p.lifts = append(p.lifts, sel.lifts)
	}
	return p
}

func (r *replay) finished(p *position) bool {
	for _, bits := range p.slots {
		if bits&bitErased == 0 {
			return false
		}
	}
	for _, bits := range p.bits {
		if bits&bitGone == 0 {
			return false
		}
	}
	for n, sel := range r.lifted {
		if sel.withdrawn != (p.lifted[n] != 0) || p.lifts[n] != 0 {
			return false
		}
	}
	return !bytes.Contains(p.jobs, []byte{0}) && (p.ticks == 0 || r.clock.Sub(p.at) >= time.Duration(p.ticks))
}

// next lists the states after one more write. The last ones are tried first.
func (r *replay) next(p *position) []*position {
	if p.step == len(r.steps) {
		return nil
	}
	s := r.steps[p.step]
	var all []*position
	switch {
	case !s.at.IsZero() && p.seen < len(r.seen) && r.seen[p.seen].at.Before(s.at):
	case s.kind == stepCommit:
		all = r.commit(p, s)
	case s.kind == stepForget:
		all = r.withdraw(p, s)
	case s.kind == stepReadmit:
		all = r.stores(p, s, func(o int) bool { return p.window[o] != 0 }, r.lift)
	case s.kind == stepSweep:
		all = r.stores(p, s, func(int) bool { return true }, func(q *position) []*position { return r.sweep(q, s) })
	}
	if s.owned || (s.quiet && (p.seen == len(r.seen) || r.seen[p.seen].at.After(s.at))) {
		return all
	}
	for n := range r.owners {
		all = append(all, r.produce(p, n)...)
	}
	for g := range r.groups {
		if q := r.extract(p, g); q != nil {
			all = append(all, q)
		}
	}
	return all
}

// hopeless reports a proposal that nothing can erase any more, or a Sweep whose
// last position is already gone.
func (r *replay) hopeless(p *position) bool {
	for o, origin := range r.origins {
		if p.bits[o]&bitGone == 0 && p.step > origin.end {
			return true
		}
	}
	return slices.ContainsFunc(r.jobs, func(j passJob) bool {
		return j.at >= 0 && p.jobs[slices.Index(r.jobs, j)] == 0 && p.bits[j.at]&bitGone != 0
	})
}

func (r *replay) epoch(p *position) uint64 {
	if p.step == 0 {
		return 0
	}
	return r.steps[p.step-1].epoch
}

// lift ends one withdrawal in every possible way. Each row of a selector counts
// its withdrawals and its lifts.
func (r *replay) lift(p *position) []*position {
	var all []*position
	for n := range r.lifted {
		if p.lifted[n] != 0 && p.lifts[n] > 0 {
			q := r.clone(p)
			q.lifted[n] = 0
			q.lifts[n]--
			all = append(all, q)
		}
	}
	return all
}

// allowed reports whether no withdrawal covers content with these sources.
func (r *replay) allowed(p *position, sources []string) bool {
	covers := func(id string) bool {
		if epoch, found := r.fixed[id]; found && epoch <= r.epoch(p) {
			return true
		}
		n := slices.IndexFunc(r.lifted, func(s selector) bool { return s.id == id })
		return n >= 0 && p.lifted[n] != 0
	}
	return !covers(kindScope) && !covers(kindSubject) &&
		!slices.ContainsFunc(sources, func(id string) bool { return covers(selectorID(kindSource, id)) })
}

// advance finishes a step. A new epoch makes every proposal stale.
func (r *replay) advance(p *position) *position {
	if s := r.steps[p.step]; s.kind != stepCommit {
		for o := range p.bits {
			p.bits[o] &^= bitFresh | bitNew
			p.near[o], p.exact[o] = 0, 0
			clear(r.products(p, o))
			clear(r.holds(p, o))
			if p.bits[o]&bitGone == 0 {
				p.window[o] = r.nearby(p, o)
			}
		}
	}
	p.step++
	return p
}

// pass moves the clock to a known time. Every write in between needed its own
// nanosecond.
func (r *replay) pass(p *position, at time.Time) bool {
	if !p.at.IsZero() && at.Sub(p.at) <= time.Duration(p.ticks) {
		return false
	}
	p.at, p.ticks = at, 0
	for _, d := range r.ends {
		if !d.at.Equal(at) {
			continue
		}
		r.release(p, r.input(d.id))
		for n, s := range r.slots {
			if slices.Contains(s.live, d.id) {
				r.stop(p, n)
				r.outdate(p, n)
			}
		}
	}
	return true
}

func (p *position) active(n int) bool {
	return p.slots[n]&(bitStored|bitInactive|bitErased) == bitStored
}

// stop ends the activity of a revision and of everything that depends on it.
func (r *replay) stop(p *position, n int) {
	if !p.active(n) {
		return
	}
	p.slots[n] |= bitInactive
	r.release(p, n)
	for m, s := range r.slots {
		if slices.Contains(s.erased, r.slots[n].owner) {
			r.outdate(p, m)
			r.stop(p, m)
		}
	}
}

// outdate ends the use of a proposal with the inputs of a revision, one of which
// is no longer active.
func (r *replay) outdate(p *position, n int) {
	for o, tag := range p.exact {
		if tag == r.slots[n].tag {
			p.bits[o] &^= bitFresh
		}
	}
}

// current returns the last stored revision of an erased record or -1.
func (r *replay) current(p *position, owner int) int {
	last := -1
	for _, n := range r.owners[owner].slots {
		if p.slots[n]&(bitStored|bitErased) == bitStored {
			last = n
		}
	}
	return last
}

// change applies one decision about an erased revision.
func (r *replay) change(p *position, n int, mode string) bool {
	if p.left[n] == 0 || p.slots[n]&bitClosed != 0 || r.current(p, r.slots[n].owner) != n {
		return false
	}
	p.left[n]--
	r.stop(p, n)
	if mode == stateSuperseded {
		p.slots[n] |= bitClosed
	}
	return true
}

// commit applies a surviving record.
func (r *replay) commit(p *position, s step) []*position {
	q := r.clone(p)
	if !r.pass(q, s.at) {
		return nil
	}
	for _, ref := range s.refs {
		if r.current(q, r.slots[ref.slot].owner) != ref.slot || q.slots[ref.slot]&bitClosed != 0 ||
			(ref.mode != "" && !r.change(q, ref.slot, ref.mode)) {
			return nil
		}
	}
	if s.origin >= 0 {
		if !r.use(q, s.origin, s.revision, s.policy) {
			return nil
		}
		r.drop(q, s.origin, r.input(s.record))
	}
	if !r.allowed(q, s.sources) || (s.group >= 0 && q.revision[r.groups[s.group].members[0]] == 0) {
		return nil
	}
	return []*position{r.advance(q)}
}

// anyPolicy marks an approval that only erased commits used. No policy version
// can contain this byte.
const anyPolicy = "\x00"

// Selectors of everything in a scope.
const (
	kindScope   = "scope"
	kindSubject = "subject"
)

// use commits a proposal revision, which it stores first if needed. A commit
// under another policy version needs another approval.
func (r *replay) use(p *position, o int, revision byte, policy string) bool {
	if !r.grow(p, o, revision) || p.revision[o] != revision || p.bits[o]&bitFresh == 0 {
		return false
	}
	known := r.policy(policy)
	switch last := number32(p.policy, o); {
	case p.bits[o]&bitCommitted == 0, last != known && last != r.policy(anyPolicy) && policy != anyPolicy:
		putNumber32(p.used, o, number32(p.used, o)+1)
		putNumber32(p.policy, o, known)
	case policy != anyPolicy:
		putNumber32(p.policy, o, known)
	}
	p.bits[o] |= bitCommitted
	p.window[o] = r.nearby(p, o)
	return number32(p.used, o) <= r.origins[o].accepted
}

func (r *replay) policy(name string) uint32 { return r.policies[name] }

// Surviving commits have no limit, so their numbers take four bytes of a state.
const wide = 4

func number32(row []byte, o int) uint32 { return binary.BigEndian.Uint32(row[o*wide:]) }

func putNumber32(row []byte, o int, n uint32) { binary.BigEndian.PutUint32(row[o*wide:], n) }

// grow stores the revisions of a proposal up to a number in the current epoch.
// Only an Extract stores proposals together.
func (r *replay) grow(p *position, o int, revision byte) bool {
	if p.bits[o]&bitGone != 0 {
		return false
	}
	for p.revision[o] < revision {
		if (p.revision[o] == 0 && r.origins[o].group >= 0) || !r.store(p, o) {
			return false
		}
	}
	return true
}

// store adds one revision of a proposal.
func (r *replay) store(p *position, o int) bool {
	r.settle(p, o)
	p.revision[o]++
	p.bits[o] = bitFresh | bitNew
	p.exact[o] = 0
	clear(r.products(p, o))
	p.near[o] = p.window[o]
	n := uint64(p.revision[o])
	epoch, known := r.origins[o].epochs[n]
	s, plain := r.origins[o].stages[n]
	held := r.holds(p, o)
	clear(held)
	for u, wanted := range r.wanted[o] {
		if wanted && !plain && r.present(p, u) {
			held[u] = 1
		}
	}
	return (!known || epoch == r.epoch(p)) && r.allowed(p, strings.Fields(s.sources))
}

// extract stores all proposals of one Extract together. All their inputs were
// active at that moment.
func (r *replay) extract(p *position, n int) *position {
	g := r.groups[n]
	if p.revision[g.members[0]] > 0 || !g.until.After(p.at) || !r.allowed(p, g.sources) ||
		slices.ContainsFunc(g.live, func(k string) bool { return !r.dated(k, p.at) }) {
		return nil
	}
	q := r.clone(p)
	for _, o := range g.members {
		if !r.store(q, o) {
			return nil
		}
		q.near[o] = r.nearby(q, o)
		q.window[o] = q.near[o]
	}
	return q
}

// dated reports whether a surviving revision was active after a time.
func (r *replay) dated(k string, at time.Time) bool {
	parts := strings.Split(k, "/")
	n, _ := strconv.Atoi(parts[2])
	spans := r.available[parts[1]]
	return n > 0 && n <= len(spans) && !spans[n-1].from.After(at) && spans[n-1].to.After(at)
}

// width is the number of revisions and inputs that unknown content may name.
func (r *replay) width() int { return len(r.slots) + len(r.inputs) }

// input returns the place of a surviving record or -1.
func (r *replay) input(id string) int {
	n := slices.Index(r.inputs, id)
	if n < 0 {
		return -1
	}
	return len(r.slots) + n
}

func (r *replay) holds(p *position, o int) []byte { return p.held[o*r.width() : (o+1)*r.width()] }

func (r *replay) present(p *position, u int) bool {
	if u < len(r.slots) {
		return p.active(u)
	}
	return r.alive(r.inputs[u-len(r.slots)], p.at)
}

// release ends the use of a revision or an input by all stored proposals.
func (r *replay) release(p *position, u int) {
	for o := range r.origins {
		r.drop(p, o, u)
	}
}

func (r *replay) drop(p *position, o, u int) {
	if u >= 0 {
		r.holds(p, o)[u] = 0
	}
}

// fits reports whether a proposal could name all inputs of a revision.
func (r *replay) fits(p *position, o int, record slot) bool {
	held := r.holds(p, o)
	return !slices.ContainsFunc(record.erased, func(owner int) bool {
		n := r.current(p, owner)
		return n < 0 || held[n] == 0
	}) && !slices.ContainsFunc(record.live, func(id string) bool { return held[r.input(id)] == 0 })
}

// nearby returns the marks of withdrawals that erase a record which is active now.
func (r *replay) nearby(p *position, o int) byte {
	var marks byte
	for n, s := range r.slots {
		if m := slices.Index(r.origins[o].marks, r.owners[s.owner].op); m >= 0 && p.active(n) {
			marks |= 1 << m
		}
	}
	return marks
}

// settle ends the time in which a commit could use the last revision. Without
// one its content remains unknown and could refer to everything available.
func (r *replay) settle(p *position, o int) {
	origin := r.origins[o]
	_, known := origin.stages[uint64(p.revision[o])]
	if known || p.bits[o]&bitNew == 0 || bytes.Contains(r.products(p, o), []byte{1}) {
		return
	}
	p.content[o] |= p.near[o]
	for m, op := range origin.marks {
		w := r.l.withdrawals[op]
		if w.kind == kindScope || w.kind == kindSubject || (w.kind == kindSource && r.allowed(p, []string{w.target})) {
			p.content[o] |= 1 << m
		}
	}
}

// products returns which records came from the last revision of a proposal.
func (r *replay) products(p *position, o int) []byte {
	return p.made[o*len(r.slots) : (o+1)*len(r.slots)]
}

// produce stores the next revision of an erased record in every possible way.
func (r *replay) produce(p *position, owner int) []*position {
	next := -1
	for _, n := range r.owners[owner].slots {
		if p.slots[n]&bitStored == 0 {
			next = n
			break
		}
	}
	if next < 0 {
		return nil
	}
	q, mode := r.clone(p), ""
	if seen := r.slots[next].seen; seen >= 0 {
		at := r.seen[seen].at
		if seen != p.seen || !r.nextTime(p).After(at) || !r.pass(q, at) {
			return nil
		}
		q.seen++
		mode = r.seen[seen].state
	} else if q.ticks++; q.ticks >= replayedWrites {
		return nil
	}
	var all []*position
	for _, d := range r.decide(q, next, mode) {
		for o := range r.origins {
			for revision := max(1, d.p.revision[o]); revision <= r.origins[o].last; revision++ {
				if made := r.clone(d.p); r.originate(made, o, revision, next, d.plain) {
					all = append(all, made)
				}
			}
		}
	}
	return all
}

func (r *replay) nextTime(p *position) time.Time {
	for _, s := range r.steps[p.step:] {
		if !s.at.IsZero() {
			return s.at
		}
	}
	return p.at
}

// choice is a new revision. A plain one changed no other revision, so its mode
// was append or duplicate.
type choice struct {
	p     *position
	plain bool
}

// decide lists the possible changes of other erased revisions by a new one. Its
// inputs must be active after them and after the end of its own last revision.
func (r *replay) decide(p *position, next int, mode string) []choice {
	owner := r.slots[next].owner
	previous := r.current(p, owner)
	var all []choice
	add := func(q *position, m string) {
		if previous >= 0 {
			if q.left[previous] > 0 {
				return
			}
			r.stop(q, previous)
		}
		if !r.dependable(q, next) {
			return
		}
		q.slots[next] = bitStored
		if m == stateConflicted {
			q.slots[next] |= bitInactive
		}
		r.expose(q, next)
		all = append(all, choice{p: q, plain: m == ""})
	}
	if mode != "" {
		for _, q := range r.changes(p, owner, mode) {
			add(q, mode)
		}
		return all
	}
	for _, m := range []string{stateSuperseded, stateConflicted} {
		for _, q := range r.changes(p, owner, m)[1:] {
			add(q, m)
		}
	}
	add(r.clone(p), "")
	return all
}

// expose lets proposals that still exist refer to a new active revision.
func (r *replay) expose(p *position, n int) {
	for o, origin := range r.origins {
		at := slices.Index(origin.marks, r.owners[r.slots[n].owner].op)
		if at >= 0 && p.active(n) && p.bits[o]&bitGone == 0 {
			p.window[o] |= 1 << at
		}
	}
}

// changes lists every choice of revisions that one decision could change. The
// first one changes nothing.
func (r *replay) changes(p *position, decider int, mode string) []*position {
	open := []*position{r.clone(p)}
	for n := range r.owners {
		c := r.current(p, n)
		if c < 0 || p.left[c] == 0 {
			continue
		}
		for _, q := range open {
			if r.spent() {
				break
			}
			changed := r.clone(q)
			if !r.change(changed, c, mode) || (n == decider && changed.own[n] == 0) {
				continue
			}
			if n == decider {
				changed.own[n]--
			}
			open = append(open, changed)
		}
	}
	return open
}

func (r *replay) dependable(p *position, next int) bool {
	for _, input := range r.slots[next].erased {
		if n := r.current(p, input); n < 0 || !p.active(n) {
			return false
		}
	}
	return !slices.ContainsFunc(r.slots[next].live, func(id string) bool { return !r.alive(id, p.at) })
}

// alive reports whether a surviving record was current and active after a time.
func (r *replay) alive(id string, at time.Time) bool {
	return slices.ContainsFunc(r.l.spans[id], func(s span) bool { return !s.from.After(at) && s.to.After(at) })
}

// originate binds an erased revision to the proposal that it came from.
func (r *replay) originate(p *position, o int, revision byte, next int, plain bool) bool {
	origin, record := r.origins[o], r.slots[next]
	mark := slices.Index(origin.marks, r.owners[record.owner].op)
	if mark < 0 || !r.allowed(p, strings.Fields(record.sources)) || !r.use(p, o, revision, anyPolicy) {
		return false
	}
	p.marked[o] |= 1 << mark
	if s, known := origin.stages[uint64(revision)]; known {
		// Only a duplicate has more inputs than its proposal.
		return s.sources == record.sources && s.produces(record.lineage) &&
			(plain || len(inputIDs(s)) == len(record.lineage))
	}
	// A proposal is older than its records.
	r.drop(p, o, next)
	made := r.products(p, o)
	made[next] = 1
	if !plain && p.exact[o] == 0 {
		if !r.fits(p, o, record) {
			return false
		}
		p.exact[o] = record.tag
		clear(r.holds(p, o))
	}
	for n, other := range r.slots {
		if made[n] == 0 {
			continue
		}
		if other.sources != record.sources {
			return false
		}
		if tag := p.exact[o]; tag > 0 && !contained(r.slots[tag-1].lineage, other.lineage) {
			return false
		}
	}
	return plain || contained(record.lineage, r.slots[p.exact[o]-1].lineage)
}

func contained(part, all map[string]bool) bool {
	for id := range part {
		if !all[id] {
			return false
		}
	}
	return true
}

// inputIDs returns the hashed record IDs of the inputs of a proposal.
func inputIDs(s stage) []string {
	var ids []string
	for _, k := range s.lineage() {
		if id := strings.Split(k, "/")[1]; !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// stores prepares the end of an epoch. Known proposal revisions of this epoch
// must exist, and others may exist when the step notices them.
func (r *replay) stores(p *position, s step, noticed func(int) bool, then func(*position) []*position) []*position {
	open := []*position{r.clone(p)}
	for o, origin := range r.origins {
		var grown []*position
		for _, q := range open {
			if q.bits[o]&bitGone != 0 {
				grown = append(grown, q)
				continue
			}
			last := origin.last
			if s.owned {
				last = q.revision[o]
			}
			grown = append(grown, r.sizes(q, o, last, noticed(o))...)
		}
		open = grown
	}
	var all []*position
	for _, q := range open {
		for o := range r.origins {
			r.settle(q, o)
		}
		all = append(all, then(q)...)
	}
	for _, q := range all {
		r.advance(q)
	}
	return slices.DeleteFunc(all, func(q *position) bool { return !r.begins(q, s) })
}

// begins reports whether the proposals that survive from a new epoch could be
// stored in it: no withdrawal covers them and their inputs are still active.
func (r *replay) begins(p *position, s step) bool {
	return (!s.proposed || r.allowed(p, s.needs)) &&
		!slices.ContainsFunc(r.l.births[s.epoch], func(b birth) bool { return !b.to.After(p.at) })
}

// sizes lists the numbers of revisions that a proposal may have when an epoch ends.
func (r *replay) sizes(p *position, o int, last byte, noticed bool) []*position {
	var all []*position
	epoch := r.epoch(p)
	for revision := p.revision[o]; revision <= last && !r.spent(); revision++ {
		stored := r.clone(p)
		if (revision > p.revision[o] && !noticed && !r.due(o, revision, epoch)) || !r.grow(stored, o, revision) {
			break
		}
		if !r.due(o, revision+1, epoch) {
			all = append(all, stored)
		}
	}
	return all
}

// due reports whether a later revision is known to belong to this epoch.
func (r *replay) due(o int, revision byte, epoch uint64) bool {
	for n := revision; n <= r.origins[o].last; n++ {
		if known, found := r.origins[o].epochs[uint64(n)]; found && known == epoch {
			return true
		}
	}
	return false
}

// withdraw applies a Forget with its whole cleanup. Proposals that it does not
// need may as well be stored later, unless a Sweep follows. That Sweep may still
// clean up for the Forget only if nothing was stored in between.
func (r *replay) withdraw(p *position, s step) []*position {
	short := p.step+1 < len(r.steps) && r.steps[p.step+1].kind == stepSweep
	then := func(q *position) []*position {
		if !r.pass(q, s.at) || !r.retire(q, s) {
			return nil
		}
		calls, valid := r.unmark(q, s)
		if !valid || s.version > calls {
			short = short || valid
			return nil
		}
		job := slices.IndexFunc(r.jobs, func(j passJob) bool { return j.owned > 0 && j.epoch+j.owned == s.epoch })
		if job < 0 {
			return []*position{q}
		}
		started := slices.IndexFunc(
			r.steps,
			func(s step) bool { return s.kind == stepSweep && s.epoch == r.jobs[job].epoch },
		)
		return r.scan(q, r.steps[started], job, true)
	}
	op := hash(s.forget.operation)
	// A proposal that refers to an active record cannot wait for the next epoch.
	needed := func(o int) bool { return p.window[o] != 0 || slices.Contains(r.origins[o].marks, op) }
	all := r.stores(p, s, needed, then)
	if short {
		all = append(all, r.stores(p, s, func(int) bool { return true }, then)...)
	}
	return all
}

// retire erases the records of a withdrawal.
func (r *replay) retire(p *position, s step) bool {
	for n, o := range r.owners {
		retired := o.epoch == s.epoch
		for _, k := range o.slots {
			switch {
			case retired && (p.slots[k]&bitStored == 0 || p.left[k] > 0 || p.own[n] > 0):
				return false
			case !retired && p.slots[k]&(bitStored|bitErased) == bitStored && r.selects(s.forget, k):
				return false
			}
		}
	}
	for n, o := range r.owners {
		if o.epoch != s.epoch {
			continue
		}
		for _, k := range o.slots {
			r.stop(p, k)
			p.slots[k] |= bitErased
		}
		p.own[n] = 0
	}
	if n := slices.IndexFunc(r.lifted, func(sel selector) bool { return sel.id == s.forget.selectorID() }); n >= 0 {
		p.lifted[n] = 1
	}
	return true
}

func (r *replay) selects(w *withdrawal, k int) bool {
	switch w.kind {
	case kindRecord:
		return false
	case kindSource:
		return slices.Contains(strings.Fields(r.slots[k].sources), w.target)
	}
	return true
}

// unmark erases the proposals that a withdrawal marked and returns the most
// calls of its cleanup.
func (r *replay) unmark(p *position, s step) (uint64, bool) {
	op := hash(s.forget.operation)
	calls, present := s.base, s.proposals
	for o, origin := range r.origins {
		alive := p.bits[o]&bitGone == 0
		if alive {
			present += uint64(p.revision[o])
		}
		mark := slices.Index(origin.marks, op)
		if mark < 0 {
			if alive && p.revision[o] > 0 && s.forget.kind != kindRecord && s.forget.kind != kindSource {
				return 0, false
			}
			r.absent(p, o, s.forget)
			continue
		}
		calls += 2
		explained := (p.marked[o]|p.content[o])&(1<<mark) != 0
		if !alive {
			if !explained {
				return 0, false
			}
			continue
		}
		if p.revision[o] != origin.last || !explained {
			return 0, false
		}
		calls += uint64(origin.last) - 1
		r.erase(p, o)
	}
	return calls + max(1, present), true
}

// absent remembers that a proposal without a mark did not name the source, so
// its content explains no later mark of the same source.
func (r *replay) absent(p *position, o int, w *withdrawal) {
	for n, op := range r.origins[o].marks {
		if later := r.l.withdrawals[op]; w.kind == kindSource && later.kind == kindSource && later.target == w.target {
			p.content[o] &^= 1 << n
		}
	}
}

func (r *replay) erase(p *position, o int) {
	p.bits[o] = bitGone
	p.content[o], p.near[o], p.window[o], p.exact[o] = 0, 0, 0, 0
	putNumber32(p.policy, o, 0)
	clear(r.products(p, o))
	clear(r.holds(p, o))
}

// sweep gives the step to every job that it could be.
func (r *replay) sweep(p *position, s step) []*position {
	if p.ticks++; p.ticks >= replayedWrites {
		return nil
	}
	// A Forget may have been unfinished only if nothing was written since.
	open := p.step > 0 && r.steps[p.step-1].kind == stepForget && !r.steps[p.step-1].owned && p.ticks == 1 &&
		r.steps[p.step-1].records == s.records && r.steps[p.step-1].proposals == s.proposals &&
		!slices.ContainsFunc(p.bits, func(b byte) bool { return b&bitNew != 0 })
	for n, j := range r.jobs {
		if j.owned > 0 && j.epoch == s.epoch {
			p.jobs[n] = 1
			return []*position{p}
		}
	}
	var all []*position
	for n, j := range r.jobs {
		if j.owned == 0 && p.jobs[n] == 0 {
			q := r.clone(p)
			q.jobs[n] = 1
			all = append(all, r.scan(q, s, n, open)...)
		}
	}
	return all
}

// rest is the largest number of steps for all remaining proposals.
func (r *replay) rest(p *position) uint64 {
	var steps uint64
	for o := range r.origins {
		if p.bits[o]&bitGone == 0 {
			steps += r.most(p, o)
		}
	}
	return steps
}

// most is the largest number of steps that a proposal takes in a Sweep.
func (r *replay) most(p *position, o int) uint64 {
	if p.revision[o] == r.origins[o].last {
		return 2*uint64(p.revision[o]) + 1
	}
	return uint64(p.revision[o])
}

// reading is a Sweep after some of the erased proposals.
type reading struct {
	p     *position
	steps uint64
	last  string
}

// scan lets the Sweep read or erase every proposal, and compares its version and
// its last position.
func (r *replay) scan(p *position, s step, job int, unbounded bool) []*position {
	j := r.jobs[job]
	steps := 2 + j.owned + j.read + s.records + s.proposals
	for _, bits := range p.slots {
		if bits&(bitStored|bitErased) == bitStored {
			steps++
		}
	}
	open := []reading{{p: p, steps: steps, last: s.last}}
	rest := r.rest(p)
	for o := range r.origins {
		if p.bits[o]&bitGone != 0 || p.revision[o] == 0 {
			continue
		}
		var all []reading
		for _, v := range open {
			all = append(all, r.read(v, o)...)
		}
		rest -= r.most(p, o)
		open = slices.DeleteFunc(all, func(v reading) bool {
			return v.steps > j.version || v.last > j.after || (!unbounded && v.steps+rest < j.version) ||
				(o >= j.at && v.last < j.after)
		})
	}
	var all []*position
	for _, v := range open {
		if v.last == j.after && (v.steps == j.version || unbounded && v.steps < j.version) {
			all = append(all, v.p)
		}
	}
	return all
}

// read keeps one proposal, or erases it at any of its revisions.
func (r *replay) read(v reading, o int) []reading {
	last := v.p.revision[o]
	at := func(n byte) string {
		return max(v.last, "proposal_revision/"+r.origins[o].id+"/"+paddedRevision(uint64(n)))
	}
	all := []reading{{p: v.p, steps: v.steps + uint64(last), last: at(last)}}
	if last != r.origins[o].last {
		return all
	}
	for n := byte(1); n <= last && !r.spent(); n++ {
		q := r.clone(v.p)
		r.erase(q, o)
		all = append(all, reading{p: q, steps: v.steps + uint64(n) + uint64(last) + 1, last: at(n)})
	}
	return all
}
