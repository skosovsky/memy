package main

import (
	"fmt"
	"reflect"
	"testing"
)

// The order of the rows decides where a search with a limit stops.
func TestTimelineKeepsOrderOfRows(t *testing.T) {
	t.Parallel()
	// Arrange
	i := &inventory{docs: map[string]object{}, input: map[string]*row{}}
	for n := range 50 {
		i.input[fmt.Sprintf("edge/record/a/lineage/i%d/%s", n, paddedRevision(1))] = &row{}
	}
	want := i.timeline().inputs

	// Act and assert
	if len(want["a/"+paddedRevision(1)]) != 50 {
		t.Fatalf("inputs=%v", want)
	}
	for range 5 {
		if got := i.timeline().inputs; !reflect.DeepEqual(got, want) {
			t.Fatal("inputs are in another order")
		}
	}
}
