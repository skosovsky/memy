// Command curation pins exact facts and reviews summaries before they are saved.
// The provider of summaries is scripted, no model is called.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/skosovsky/memy"
)

const wide = 1 << 14

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	directory, err := os.MkdirTemp("", "memy-curation-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	d, done, err := openDesk(ctx, filepath.Join(directory, "copies.db"))
	if err != nil {
		return err
	}
	defer done()
	if err = d.show(ctx); err != nil {
		return err
	}
	results, err := compare(ctx, directory)
	if err != nil {
		return err
	}
	fmt.Printf("%-28s %5s %6s %6s %5s %10s %5s %6s\n",
		"after a correction", "calls", "input", "output", "units", "exceptions", "lost", "manual")
	for _, r := range results {
		fmt.Printf("%-28s %5d %6d %6d %5d %10d %5d %6d\n",
			r.name, r.calls, r.input, r.output, r.units, r.expected, r.lost, r.manualFix)
	}
	return nil
}

func (d desk) show(ctx context.Context) error {
	if err := d.pinning(ctx); err != nil {
		return err
	}
	return d.reviewing(ctx)
}

func (d desk) pinning(ctx context.Context) error {
	old, err := d.observe(ctx, statement{
		source: "pin-1", id: addressTopic, text: Preference{Topic: addressTopic, Rule: "use the yard entrance"},
		previous: 0, at: d.clock.Now(),
	})
	if err != nil {
		return err
	}
	p := &pins{}
	p.add(old)
	newer, err := d.observe(ctx, statement{
		source: "pin-2", id: addressTopic, text: Preference{Topic: addressTopic, Rule: "use the main entrance"},
		previous: old.Revision, at: d.clock.Now(),
	})
	if err != nil {
		return err
	}
	for range 2 {
		_, result, notices, err := d.deliver(ctx, owner, p, nil, wide)
		if err != nil {
			return err
		}
		fmt.Printf("pinned revision %d: %s, facts in the context: %d\n",
			notices[0].pin.Revision, notices[0].state, len(result.Projections))
		p.replace(old, newer) // the person agreed to the newer revision
	}
	return nil
}

func (d desk) reviewing(ctx context.Context) error {
	var inputs []memy.RevisionRef
	for _, o := range []seen{
		{"r-1", Preference{Topic: callsTopic, Rule: callFirst, Except: "weekends"}},
		{"r-2", Preference{Topic: callsTopic, Rule: callFirst}},
		{"r-3", Preference{Topic: callsTopic, Rule: callFirst, Not: true}},
	} {
		ref, err := d.observe(ctx, statement{source: o.id, id: o.id, text: o.text, previous: 0, at: d.clock.Now()})
		if err != nil {
			return err
		}
		inputs = append(inputs, ref)
	}
	for _, step := range []struct {
		operation string
		mode      memy.ConsolidationMode
		provider  memy.Consolidator[Preference, string]
	}{{"domain", memy.DomainMerge, newest()}, {"semantic", memy.SemanticMerge, careless()}} {
		proposals, err := d.summarize(ctx, step.operation, step.mode, inputs, usualBudget(), step.provider)
		if err != nil {
			return err
		}
		r, err := d.examine(ctx, proposals[0])
		if err != nil {
			return err
		}
		fmt.Printf(
			"%s summary: %s\n  losses: %s\n  hidden losses: %d\n",
			step.operation,
			r.summary,
			r.losses,
			len(r.hidden),
		)
	}
	return nil
}
