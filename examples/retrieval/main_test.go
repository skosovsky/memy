package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// The body is the control sample of package envelope, produced by real recall.
func TestRetrievalBodyAndDependencies(t *testing.T) {
	// Arrange.
	want, err := os.ReadFile("../../envelope/testdata/retrieval.json")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	// Act.
	err = run(&out)
	// Assert.
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"Final body (1494/1494 bytes/json, receipt excluded): " + string(want) + "\n",
		"Dependencies: [{RecordID:a Revision:1} {RecordID:b Revision:1} {RecordID:c Revision:1}]\n",
	} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("missing %q in\n%s", line, out.String())
		}
	}
}
