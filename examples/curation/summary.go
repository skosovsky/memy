package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/reference"
)

const (
	threshold   = 3 // observations of one topic, chosen by the application
	inputBytes  = 1 << 16
	outputBytes = 1 << 16
	costUnits   = 16
	summaryRule = "merge-preferences/v1"
	leftOut     = "not included: " // a loss is named by the exact words of the statement
)

var errNotDue = errors.New("curation: too few observations for a summary")

// summarize asks for proposals about exact revisions once the threshold is reached.
func (d desk) summarize(
	ctx context.Context, operation string, mode memy.ConsolidationMode, inputs []memy.RevisionRef,
	budget memy.Budget, provider memy.Consolidator[Preference, string],
) ([]proposal, error) {
	if len(inputs) < threshold {
		return nil, errNotDue
	}
	return memy.Consolidate(ctx, d.engine, owner, d.scope, memy.ConsolidationRequest{
		OperationID:   operation,
		Purpose:       helping,
		PolicyVersion: summaryRule,
		Mode:          mode,
		Inputs:        inputs,
		Budget:        budget,
	}, provider)
}

func usualBudget() memy.Budget {
	return memy.Budget{InputBytes: inputBytes, OutputBytes: outputBytes, CostUnits: costUnits}
}

// newest is a domain rule: the last statement of the client wins, even when it was
// recorded earlier than an older one. The loss is written down.
func newest() memy.Consolidator[Preference, string] {
	return reference.MergeFunc[Preference, string](
		func(_ context.Context, inputs []record, _ memy.Budget) (merged, error) {
			last := slices.MaxFunc(inputs, func(a, b record) int {
				return cmp.Or(
					a.ObservedAt.Compare(b.ObservedAt), a.RecordedAt.Compare(b.RecordedAt))
			})
			result := suggestion{
				Payload:    last.Payload,
				Evidence:   "the last statement of the topic",
				ObservedAt: last.ObservedAt,
			}
			for _, r := range inputs {
				if r.ID != last.ID && r.Payload != last.Payload {
					result.Losses = append(result.Losses, leftOut+words(r.Payload))
				}
			}
			if len(result.Losses) != 0 {
				result.Uncertainties = []string{"the statements disagree"}
			}
			return merged{Suggestions: []suggestion{result}, CostUnits: 1, Utility: 1}, nil
		})
}

// careless plays a model that writes a fluent summary and loses an exception.
func careless() memy.Consolidator[Preference, string] {
	return reference.MergeFunc[Preference, string](
		func(_ context.Context, inputs []record, _ memy.Budget) (merged, error) {
			result := suggestion{
				Payload:  Preference{Topic: inputs[0].Payload.Topic, Rule: inputs[0].Payload.Rule},
				Evidence: "a summary of the model", ObservedAt: inputs[0].ObservedAt,
			}
			return merged{Suggestions: []suggestion{result}, CostUnits: int64(len(inputs)), Utility: 1}, nil
		})
}

func words(p Preference) string {
	text := p.Topic + ": " + p.Rule
	if p.Not {
		text = p.Topic + ": not " + p.Rule
	}
	if p.Except != "" {
		text += ", except " + p.Except
	}
	return text
}

// review is what a person sees before Accept.
type review struct {
	summary, sources, losses, uncertainties string
	hidden                                  []string
}

// examine compares the proposal with its exact inputs. hidden lists prohibitions
// and exceptions that the summary dropped without saying so.
func (d desk) examine(ctx context.Context, p proposal) (review, error) {
	s := p.Suggestion
	result := review{
		summary: words(
			s.Payload,
		),
		losses:        strings.Join(s.Losses, "; "),
		uncertainties: strings.Join(s.Uncertainties, "; "),
	}
	ids := make([]string, 0, len(s.Sources))
	for _, source := range s.Sources {
		ids = append(ids, source.ID)
	}
	result.sources = strings.Join(ids, ", ")
	for _, ref := range s.Lineage {
		input, err := d.get(ctx, ref.RecordID)
		if err != nil {
			return review{}, err
		}
		if input.Revision != ref.Revision {
			return review{}, memy.ErrStaleInput
		}
		if input.Payload.Topic != s.Payload.Topic {
			continue // a summary of several topics lists every input for each of them
		}
		if !keeps(s.Payload, input.Payload) && !slices.Contains(s.Losses, leftOut+words(input.Payload)) {
			result.hidden = append(result.hidden, words(input.Payload))
		}
	}
	return result, nil
}

// keeps is true when the summary does not lose a prohibition or an exception. They
// survive only as they were said: another prohibition or an added exception is a loss.
func keeps(summary, said Preference) bool {
	if said.Not != summary.Not {
		return false
	}
	plain := !said.Not && said.Except == ""
	return plain || (said.Rule == summary.Rule && said.Except == summary.Except)
}

// missing lists the statements whose whole topic has no summary. A check of one
// summary cannot see them.
func (d desk) missing(ctx context.Context, inputs []memy.RevisionRef, proposals []proposal) ([]string, error) {
	var left []string
	for _, ref := range inputs {
		input, err := d.get(ctx, ref.RecordID)
		if err != nil {
			return nil, err
		}
		if input.Revision != ref.Revision {
			return nil, memy.ErrStaleInput
		}
		if !slices.ContainsFunc(proposals, func(p proposal) bool {
			return p.Suggestion.Payload.Topic == input.Payload.Topic
		}) {
			left = append(left, words(input.Payload))
		}
	}
	return left, nil
}

// apply records an approved summary as a new fact that depends on its inputs.
func (d desk) apply(ctx context.Context, id string, p proposal) (memy.RevisionRef, error) {
	return d.approve(ctx, "commit-"+id, id, 0, p, memy.Reconciliation{
		Mode: memy.Append, PolicyVersion: summaryRule, Basis: "a reviewed summary",
	})
}

func size(values ...any) (int, error) {
	total := 0
	for _, value := range values {
		raw, err := json.Marshal(value)
		if err != nil {
			return 0, fmt.Errorf("size: %w", err)
		}
		total += len(raw)
	}
	return total, nil
}
