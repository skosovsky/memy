package main

import (
	"testing"
	"time"
)

// A source may have the name of a record, which is not its input then.
func TestEffortCountsOnlyRecords(t *testing.T) {
	t.Parallel()
	// Arrange
	effort := func(source string) int {
		i := &inventory{docs: map[string]object{}, input: map[string]*row{}}
		l := i.timeline()
		l.retired["x"] = time.Now().Format(time.RFC3339Nano)
		l.spans["x"] = make([]span, 100)
		for n := range 100 {
			l.inputs["x/"+erasedRevision(n)] = []edge{{relation: kindSource, match: source}}
		}
		return l.effort()
	}

	// Act
	same, other := effort("x"), effort("y")

	// Assert
	if same != other {
		t.Fatalf("effort=%d, with another source %d", same, other)
	}
}
