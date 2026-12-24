package main

import "time"

// creation bounds the moment a proposal revision was stored: after its inputs,
// before anything made from it and before any input was replaced.
type creation struct{ after, before time.Time }

func (c *creation) join(other *creation) {
	if other.after.After(c.after) {
		c.after = other.after
	}
	if !other.before.IsZero() && (c.before.IsZero() || other.before.Before(c.before)) {
		c.before = other.before
	}
}

// creatable orders proposals against commits. Commits have distinct times, the
// revisions of a proposal follow each other, and one Extract stores all of its
// proposals at once.
func (i *inventory) creatable(l *timeline) bool {
	bounds := map[string][]*creation{}
	for id, r := range l.reviews {
		bounds[id] = i.bounds(l, r, i.reviews[id])
	}
	for k, doc := range i.docs {
		if text(doc, "kind") == kindOperation && text(i.get(k), "action") == "extract" {
			shareCreation(items(i.get(k), "proposals"), bounds)
		}
	}
	for _, b := range bounds {
		if !inOrder(b) {
			return false
		}
	}
	return true
}

// shareCreation gives the first revisions of one Extract the same limits.
func shareCreation(proposals []any, bounds map[string][]*creation) {
	shared := &creation{after: time.Time{}, before: time.Time{}}
	for _, v := range proposals {
		ref, _ := v.(object)
		if b := bounds[hash(text(ref, "id"))]; len(b) > 0 {
			shared.join(b[0])
			b[0] = shared
		}
	}
}

func inOrder(revisions []*creation) bool {
	var after time.Time
	for _, c := range revisions {
		if c.after.After(after) {
			after = c.after
		}
		if !c.before.IsZero() && !after.Before(c.before) {
			return false
		}
	}
	return true
}

// bounds lists every revision in order, with the limits of later revisions.
func (i *inventory) bounds(l *timeline, r *review, revisions uint64) []*creation {
	all := make([]*creation, revisions)
	for n := range all {
		all[n] = &creation{after: time.Time{}, before: time.Time{}}
	}
	for n, s := range r.stages {
		for _, k := range s.lineage() {
			all[n-1].join(&creation{after: moment(i.get(k), fieldRecordedAt), before: i.lifetime(l, k).at})
		}
	}
	for _, c := range r.commits {
		all[c.revision-1].join(&creation{after: time.Time{}, before: c.at})
		if c.revision < revisions {
			// Revise ends the approval of the revision before it.
			all[c.revision].join(&creation{after: c.at, before: time.Time{}})
		}
	}
	for n := len(all) - 1; n > 0; n-- {
		all[n-1].join(&creation{after: time.Time{}, before: all[n].before})
	}
	return all
}
