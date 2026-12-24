package memy

import (
	"testing"
	"time"
)

func TestPurgeReceiptStateMatchesParticipants(t *testing.T) {
	// Arrange.
	scope := Scope{Tenant: "tenant", Namespace: "namespace", Subject: "subject"}
	ack := SinkResult{Name: "index", Acknowledged: true, ErrorCode: ""}
	waiting := SinkResult{Name: "summary", Acknowledged: false, ErrorCode: ""}
	failed := SinkResult{Name: "summary", Acknowledged: false, ErrorCode: purgeUnsupported}
	for _, tc := range []struct {
		name  string
		state PurgeState
		sinks []SinkResult
		valid bool
	}{
		{"pending/all-acknowledged", PurgePending, []SinkResult{ack}, false},
		{"pending/blocked", PurgePending, []SinkResult{ack, failed}, false},
		{"failed/no-blocking-error", PurgeFailed, []SinkResult{ack, waiting}, false},
		{"failed/no-participants", PurgeFailed, []SinkResult{}, false},
		{"pending/partial", PurgePending, []SinkResult{ack, waiting}, true},
		{"pending/no-participants", PurgePending, []SinkResult{}, true},
		{"failed/blocked", PurgeFailed, []SinkResult{ack, failed}, true},
		{"canonical/chunk-acknowledged", RevocationCommitted, []SinkResult{ack}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := PurgeReceipt{
				Batch: PurgeBatch{
					OperationID: "forget", Scope: scope, Epoch: 1,
					Selector: Selector{Kind: SelectScope, ID: ""}, Records: []string{}, Chunk: 1,
				},
				State:             tc.state,
				Sinks:             tc.sinks,
				RevokedAt:         time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
				CanonicalComplete: true,
			}

			// Act.
			valid := validPurge(&receipt)

			// Assert.
			if valid != tc.valid {
				t.Fatalf("validPurge=%t, want %t", valid, tc.valid)
			}
		})
	}
}
