package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/examples/managed-projections/checkpoint"
	"github.com/skosovsky/memy/reference"
	"github.com/skosovsky/memy/store/memory"
)

const (
	repeats     = 3
	corrections = 6
	perTopic    = 3
	// remembered is an assumption about the scripted provider, not a measured
	// property of any model: it keeps this many exceptions of one request.
	remembered = 2
)

// seen is one observation of the synthetic set.
type seen struct {
	id   string
	text Preference
}

// observations has four topics with three statements each. Three exceptions are mandatory.
func observations() []seen {
	var all []seen
	for _, topic := range []struct{ name, rule, except string }{
		{callsTopic, callFirst, "weekends"},
		{"parcels", "leave at the door", "fragile goods"},
		{"time", "deliver after 18:00", "Friday"},
		{"documents", "send by mail", ""},
	} {
		for i := range perTopic {
			text := Preference{Topic: topic.name, Rule: topic.rule}
			if i == 0 {
				text.Except = topic.except
			}
			all = append(all, seen{fmt.Sprintf("%s-%d", topic.name, i), text})
		}
	}
	return all
}

type cost struct {
	name                      string
	calls, input, output      int
	units                     int64
	expected, lost, manualFix int
}

// forgetful writes one line per topic and keeps only the first exceptions.
func forgetful(c *cost) memy.Consolidator[Preference, string] {
	return reference.MergeFunc[Preference, string](
		func(_ context.Context, inputs []record, _ memy.Budget) (merged, error) {
			c.calls++
			c.units += int64(len(inputs))
			lines := make(map[string]int)
			var found []suggestion
			kept := 0
			for _, r := range inputs {
				bytes, err := size(r.Payload)
				if err != nil {
					return merged{}, err
				}
				c.input += bytes
				at, ok := lines[r.Payload.Topic]
				if !ok {
					at = len(found)
					lines[r.Payload.Topic] = at
					line := r.Payload
					line.Except = ""
					found = append(found, suggestion{Payload: line, Evidence: "a summary", ObservedAt: r.ObservedAt})
				}
				if r.Payload.Except != "" && kept < remembered {
					found[at].Payload.Except = r.Payload.Except
					kept++
				}
			}
			for _, s := range found {
				bytes, err := size(s.Payload)
				if err != nil {
					return merged{}, err
				}
				c.output += bytes
			}
			return merged{Suggestions: found, CostUnits: int64(len(inputs)), Utility: 1}, nil
		})
}

// compare corrects single observations and builds the summary again: either of
// everything or only of the changed topic.
func compare(ctx context.Context, directory string) ([]cost, error) {
	results := []cost{{name: "reset the whole summary"}, {name: "rebuild the changed topic"}}
	for i := range results {
		for repeat := range repeats {
			if err := replay(ctx, directory, repeat, i == 0, &results[i]); err != nil {
				return nil, err
			}
		}
	}
	return results, nil
}

func replay(ctx context.Context, directory string, repeat int, whole bool, c *cost) error {
	d, done, err := openDesk(ctx, filepath.Join(directory, fmt.Sprintf("%t-%d.db", whole, repeat)))
	if err != nil {
		return err
	}
	defer done()
	all := observations()
	// Each repetition reads the observations in another order.
	all = append(all[repeat:len(all):len(all)], all[:repeat]...)
	refs := make([]memy.RevisionRef, len(all))
	for i, o := range all {
		if refs[i], err = d.observe(ctx, statement{
			source: o.id, id: o.id, text: o.text, previous: 0, at: d.clock.Now(),
		}); err != nil {
			return err
		}
	}
	for n := range corrections {
		at := (n*perTopic + repeat) % len(all)
		if refs[at], err = d.observe(ctx, statement{
			source: fmt.Sprintf("%s-again-%d", all[at].id, n), id: all[at].id, text: all[at].text,
			previous: refs[at].Revision, at: d.clock.Now(),
		}); err != nil {
			return err
		}
		inputs := refs
		if !whole {
			inputs = nil
			for i, o := range all {
				if o.text.Topic == all[at].text.Topic {
					inputs = append(inputs, refs[i])
				}
			}
		}
		if err = d.rebuild(ctx, fmt.Sprintf("summary-%d", n), inputs, c); err != nil {
			return err
		}
	}
	return nil
}

func (d desk) rebuild(ctx context.Context, operation string, inputs []memy.RevisionRef, c *cost) error {
	proposals, err := d.summarize(ctx, operation, memy.SemanticMerge, inputs, usualBudget(), forgetful(c))
	if err != nil {
		return err
	}
	for _, ref := range inputs {
		r, readErr := d.get(ctx, ref.RecordID)
		if readErr != nil {
			return readErr
		}
		if r.Payload.Except != "" {
			c.expected++
		}
	}
	missing, err := d.missing(ctx, inputs, proposals)
	if err != nil {
		return err
	}
	c.lost += len(missing)
	for _, p := range proposals {
		seen, readErr := d.examine(ctx, p)
		if readErr != nil {
			return readErr
		}
		c.lost += len(seen.hidden)
		if len(seen.hidden) != 0 {
			c.manualFix++ // a person has to correct or reject this line
		}
	}
	return nil
}

func openDesk(ctx context.Context, copiesPath string) (desk, func(), error) {
	copies, err := checkpoint.Open(ctx, copiesPath, "copies")
	if err != nil {
		return desk{}, nil, err
	}
	store := memory.New()
	done := func() {
		if closeErr := store.Close(); closeErr != nil {
			fmt.Fprintln(os.Stderr, "close the store")
		}
		if closeErr := copies.Close(); closeErr != nil {
			fmt.Fprintln(os.Stderr, "close the copies")
		}
	}
	d, err := newDesk(store, copies)
	if err != nil {
		done()
		return desk{}, nil, err
	}
	return d, done, nil
}
