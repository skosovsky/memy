package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

// The previous engine refused content with more than 10000 inputs, however many
// steps lead to them.
func TestLineageHasALimit(t *testing.T) {
	t.Parallel()
	link := func(n int) object {
		return object{"record_id": paddedRevision(uint64(n)), "revision": json.Number("1")}
	}
	for name, c := range map[string]struct {
		shared, last int
		proposal     bool
		want         bool
	}{
		"record_at_limit":     {5000, 10000, false, true},
		"record_over_limit":   {5000, 10001, false, false},
		"proposal_at_limit":   {5000, 10000, true, true},
		"proposal_over_limit": {5000, 10001, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange: two records share half of their inputs.
			i := &inventory{docs: map[string]object{}, input: map[string]*row{}}
			store := func(k, at string, inputs []any) {
				i.docs[k] = object{
					"kind": kindRecord,
					"data": object{fieldLineage: inputs, fieldRecordedAt: at, "initial_state": "active"},
				}
				i.input[k] = &row{data: []byte("{}")}
			}
			var left, right []any
			for n := 1; n < c.last; n++ {
				store(refKey(link(n)), "2025-01-01T00:00:00Z", nil)
				if n < c.last-1 {
					left = append(left, link(n))
				}
				if n > c.shared {
					right = append(right, link(n))
				}
			}
			store(refKey(link(20001)), "2025-01-01T00:00:01Z", left)
			top := refKey(link(20002))
			if c.proposal {
				top = "proposal_revision/p/1"
			}
			store(top, "2025-01-01T00:00:02Z", append([]any{link(20001)}, right...))

			// Act
			got := i.readable(i.timeline())

			// Assert
			if got != c.want {
				t.Fatalf("readable=%v", got)
			}
		})
	}
}

// The links of an erased revision do not tell the revision of its input.
func TestLineageLimitOfUnknownRevisions(t *testing.T) {
	t.Parallel()
	direct := func(n int) [][]string {
		all := make([][]string, 0, n)
		for j := range n {
			all = append(all, []string{"record/" + paddedRevision(uint64(j)) + "/1"})
		}
		return all
	}
	for name, c := range map[string]struct {
		first, second int
		want          bool
	}{
		"both_at_limit":      {9999, 9999, true},
		"both_over_limit":    {10000, 10000, false},
		"one_within_limit":   {10000, 9999, true},
		"other_within_limit": {5, 10000, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			a := ancestry{active: nil, bounds: map[string]int{}, inputs: map[string][][]string{
				"record/w/1": direct(c.first), "record/w/2": direct(c.second),
			}}

			// Act
			got := a.readable([][]string{{"record/w/1", "record/w/2"}}, always())

			// Assert
			if got != c.want {
				t.Fatalf("readable=%v", got)
			}
		})
	}
}

// One record has the same revision everywhere among the inputs.
func TestLineageUsesOneRevision(t *testing.T) {
	t.Parallel()
	// Arrange: each choice of w is too large, through b or directly.
	inputs := map[string][][]string{"record/b/1": {{"record/w/1", "record/w/2"}}}
	for n := range 10000 {
		k := []string{"record/" + paddedRevision(uint64(n)) + "/1"}
		inputs["record/w/1"] = append(inputs["record/w/1"], k)
	}
	a := ancestry{active: nil, bounds: map[string]int{}, inputs: inputs}

	// Act and assert
	if a.readable([][]string{{"record/b/1"}, {"record/w/1"}}, always()) {
		t.Fatal("the known revision is ignored")
	}
	if !a.readable([][]string{{"record/b/1"}, {"record/w/2"}}, always()) {
		t.Fatal("the other revision is counted")
	}
}

// Another input can name the exact revision of a record that an erased one uses.
func TestLineageCountsSharedInputOnce(t *testing.T) {
	t.Parallel()
	// Arrange: 9998 records, w and x. The top names x without its revision.
	x := []string{"record/x/1", "record/x/2"}
	top := [][]string{x, {"record/w/1"}}
	for n := range 9998 {
		top = append(top, []string{"record/" + paddedRevision(uint64(n)) + "/1"})
	}
	a := ancestry{active: nil, bounds: map[string]int{}, inputs: map[string][][]string{"record/w/1": {{"record/x/2"}}}}

	// Act and assert
	if !a.readable(top, always()) {
		t.Fatal("the shared input is counted twice")
	}
	if a.readable(append(top, []string{"record/y/1"}), always()) {
		t.Fatal("the limit is ignored")
	}
}

// The first revision of x used the first one of w, and the second the second.
// No name order may mix them.
func TestLineageDoesNotMixRevisions(t *testing.T) {
	t.Parallel()
	direct := func(from, to int) [][]string {
		var all [][]string
		for n := from; n < to; n++ {
			all = append(all, []string{"record/" + paddedRevision(uint64(n)) + "/1"})
		}
		return all
	}
	for _, names := range [][2]string{{"b", "d"}, {"d", "b"}} {
		// Arrange
		w, x := "record/"+names[0]+"/", "record/"+names[1]+"/"
		a := ancestry{active: nil, bounds: map[string]int{}, inputs: map[string][][]string{
			w + "2": direct(0, 5000),
			x + "1": append(direct(0, 5000), []string{w + "1"}),
			x + "2": {{w + "2"}},
		}}

		// Act and assert
		top := append(direct(5000, 10000), []string{w + "1", w + "2"}, []string{x + "1", x + "2"})
		if a.readable(top, always()) {
			t.Fatalf("%v: revisions of different times are mixed", names)
		}
	}
}

// Only the revisions w@1 and x@2 are small, but they were never active together.
func TestLineageRevisionsWereActiveTogether(t *testing.T) {
	t.Parallel()
	at := func(hour int) time.Time { return time.Date(2025, 1, 1, hour, 0, 0, 0, time.UTC) }
	large := make([][]string, 0, 10000)
	for n := range 10000 {
		large = append(large, []string{"record/" + paddedRevision(uint64(n)) + "/1"})
	}
	for name, c := range map[string]struct {
		started int
		want    bool
	}{"together": {1, true}, "apart": {3, false}, "replaced": {2, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			a := ancestry{
				bounds: map[string]int{},
				inputs: map[string][][]string{"record/w/2": large, "record/x/1": large},
				active: map[string]birth{
					"record/w/1": {from: at(0), to: at(2)}, "record/x/2": {from: at(c.started), to: at(4)},
				},
			}

			// Act
			got := a.readable([][]string{{"record/w/1", "record/w/2"}, {"record/x/1", "record/x/2"}}, always())

			// Assert
			if got != c.want {
				t.Fatalf("readable=%v", got)
			}
		})
	}
}

// The possible revisions of x, y and v refer to each other in a circle. The
// answer may not depend on the revision that is counted first.
func TestLineageCircleHasOneAnswer(t *testing.T) {
	t.Parallel()
	direct := func(from, to int) [][]string {
		var all [][]string
		for n := from; n < to; n++ {
			all = append(all, []string{"record/" + paddedRevision(uint64(n)) + "/1"})
		}
		return all
	}
	x, y := []string{"record/x/1", "record/x/2"}, []string{"record/y/1", "record/y/2"}
	inputs := map[string][][]string{
		"record/x/1": append(direct(0, 6000), y),
		"record/x/2": append(direct(0, 6000), []string{"record/v/1", "record/v/2"}),
		"record/v/1": {x},
		"record/y/2": append(direct(6000, 9000), x),
	}
	for first := range inputs {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			// Arrange
			a := ancestry{active: nil, bounds: map[string]int{}, inputs: inputs}
			a.bound(first)

			// Act
			got := a.readable(append(direct(9000, 11000), []string{"record/y/2"}), always())

			// Assert
			if got {
				t.Fatal("a record with more than 10000 inputs is accepted")
			}
		})
	}
}

// p and q used different revisions of m. The name of a third input may not hide
// it.
func TestLineageInputsNeedOneRevision(t *testing.T) {
	t.Parallel()
	direct := make([][]string, 0, 6000)
	for n := range 6000 {
		direct = append(direct, []string{"record/" + paddedRevision(uint64(n)) + "/1"})
	}
	for _, other := range []string{"b", "z"} {
		for _, second := range []string{"3", "2"} {
			t.Run(other+second, func(t *testing.T) {
				t.Parallel()
				// Arrange
				a := ancestry{active: nil, bounds: map[string]int{}, inputs: map[string][][]string{
					"record/p/1": append(slices.Clone(direct), []string{"record/m/1", "record/m/2"}),
					"record/q/1": append(slices.Clone(direct), []string{"record/m/" + second, "record/m/4"}),
				}}

				// Act
				got := a.readable([][]string{
					{"record/p/1"}, {"record/q/1"}, {"record/" + other + "/1", "record/" + other + "/2"},
				}, always())

				// Assert
				if got != (second == "2") {
					t.Fatalf("readable=%v", got)
				}
			})
		}
	}
}
