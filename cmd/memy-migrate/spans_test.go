package main

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

// Two erased records of one withdrawal leave no dates of their own, so only
// their edges can show an impossible order.
func TestErasedInputsHaveAnOrder(t *testing.T) {
	t.Parallel()
	const end = "2025-01-02T00:00:00Z"
	erased := func(revisions map[string]uint64, inputs map[string]string) (*inventory, *timeline) {
		i := &inventory{docs: map[string]object{}, input: map[string]*row{}}
		l := i.timeline()
		for id, n := range revisions {
			i.docs["head/"+id] = object{"kind": kindRecord, "data": object{
				"id":            id,
				"state":         stateRevoked,
				"revision":      json.Number(strconv.FormatUint(n+1, 10)),
				fieldRecordedAt: end,
			}}
			l.retired[id] = end
			for j := uint64(1); j <= n; j++ {
				i.input["record/"+id+"/"+paddedRevision(j)] = &row{}
			}
		}
		for ref, input := range inputs {
			l.inputs[ref] = append(l.inputs[ref], edge{relation: fieldLineage, match: input})
			l.dependents[fieldLineage+"/"+input] = append(l.dependents[fieldLineage+"/"+input], ref[:1])
		}
		return i, l
	}
	first, second := "/"+paddedRevision(1), "/"+paddedRevision(2)
	for name, c := range map[string]struct {
		revisions map[string]uint64
		inputs    map[string]string
		want      bool
	}{
		"chain": {map[string]uint64{"a": 1, "b": 1, "c": 1}, map[string]string{"b" + first: "a", "c" + first: "b"}, true},
		"cycle": {map[string]uint64{"a": 1, "b": 1}, map[string]string{"a" + first: "b", "b" + first: "a"}, false},
		// Each second revision used the other record and ended what that one used.
		"crossed":   {map[string]uint64{"a": 2, "b": 2}, map[string]string{"a" + second: "b", "b" + second: "a"}, false},
		"own_input": {map[string]uint64{"a": 2, "b": 1}, map[string]string{"b" + first: "a", "a" + second: "b"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			i, l := erased(c.revisions, c.inputs)

			// Act
			got := i.settle(l)

			// Assert
			if got != c.want {
				t.Fatalf("settle=%v", got)
			}
		})
	}
}

// r used a and b at one time. The first b had ended before a began, so r is not
// older than the second b, and c may not have used it before. Either revision of r
// could be the input of c, so c does not limit them.
func TestBoundsNarrowUntilNothingChanges(t *testing.T) {
	t.Parallel()
	const end = "2025-01-02T00:00:00Z"
	at := func(hour int) time.Time { return time.Date(2025, 1, 1, hour, 0, 0, 0, time.UTC) }
	seen := func(hour int, revision uint64, created bool) sighting {
		return sighting{
			at: at(hour), epoch: 0, revision: revision, created: created, closed: false, ended: !created, state: "",
		}
	}
	for name, c := range map[string]struct {
		used int
		want bool
	}{"before": {4, false}, "after": {9, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 50 {
				// Arrange
				i := &inventory{docs: map[string]object{}, input: map[string]*row{}}
				l := i.timeline()
				for id, n := range map[string]uint64{"a": 1, "b": 2, "c": 1, "r": 2} {
					i.docs["head/"+id] = object{"kind": kindRecord, "data": object{
						"id": id, "state": stateRevoked,
						"revision": json.Number(strconv.FormatUint(n+1, 10)), fieldRecordedAt: end,
					}}
					l.retired[id] = end
				}
				l.sightings = map[string][]sighting{
					"a": {seen(3, 1, true)}, "b": {seen(2, 1, false), seen(8, 2, true)}, "c": {seen(c.used, 1, false)},
				}
				first := "/" + paddedRevision(1)
				for _, link := range [][2]string{{"r", "b"}, {"r", "a"}, {"c", "r"}} {
					ref, input := link[0]+first, fieldLineage+"/"+link[1]
					l.inputs[ref] = append(l.inputs[ref], edge{relation: fieldLineage, match: link[1]})
					l.dependents[input] = append(l.dependents[input], link[0])
				}

				// Act
				got := i.settle(l)

				// Assert
				if got != c.want {
					t.Fatalf("settle=%v", got)
				}
			}
		})
	}
}
