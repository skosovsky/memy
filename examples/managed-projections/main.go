// Command managed-projections demonstrates durable host-owned checkpoint cleanup.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/examples/managed-projections/host"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "memy-managed-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	session, err := host.Open(ctx, dir)
	if err != nil {
		return err
	}
	defer func() {
		if session != nil {
			_ = session.Close()
		}
	}()
	scope := memy.Scope{Tenant: "tenant", Namespace: "knowledge", Subject: "user"}
	if err = session.Provision(scope); err != nil {
		return err
	}
	selected, omitted, key, err := saveCheckpoint(ctx, session, scope)
	if err != nil {
		return err
	}
	if err = session.Close(); err != nil {
		return err
	}
	session, err = host.Open(ctx, dir)
	if err != nil {
		return err
	}
	if err = session.Provision(scope); err != nil {
		return err
	}
	if err = readCheckpoint(ctx, session, scope, key); err != nil {
		return err
	}
	// Revoke the omitted record only. The stored body still names it.
	session.Checkpoints.FailPurge(errors.New("sink temporarily unavailable"))
	receipt, err := session.Forget(ctx, scope, omitted)
	if err != nil || receipt.State == memy.PurgeComplete {
		return errors.New("failed sink incorrectly completed purge")
	}
	if err = session.Close(); err != nil {
		return err
	}
	session, err = host.Open(ctx, dir)
	if err != nil {
		return err
	}
	if err = session.Provision(scope); err != nil {
		return err
	}
	if err = readCheckpoint(ctx, session, scope, key); err == nil {
		return errors.New("revoked checkpoint served")
	}
	recovered, err := session.Forget(ctx, scope, omitted)
	if err != nil || recovered.State != memy.PurgeComplete || recovered.Batch.OperationID != receipt.Batch.OperationID {
		return errors.New("retry did not complete")
	}
	_, recalled, err := session.Prepare(ctx, scope, []memy.RevisionRef{selected, omitted}, 0)
	if err != nil || len(recalled.Projections) != 1 || recalled.Projections[0].RecordID != selected.RecordID {
		return errors.New("late search resurrected knowledge or lost an independent record")
	}
	fmt.Println(
		"Complete body stored; revoking the omitted record blocked reads after restart; the same operation completed; the selected record stayed available.",
	)
	return nil
}

func readCheckpoint(ctx context.Context, session *host.Session, scope memy.Scope, key string) error {
	saved, err := session.Read(ctx, scope, key)
	if err != nil {
		return err
	}
	if len(saved.Value.Projections) != 1 || len(saved.Value.Omissions) != 1 {
		return errors.New("checkpoint lost a dependency")
	}
	return nil
}

// bodyLimit fits the short record and the omission of the long one.
const bodyLimit = 1200

func saveCheckpoint(
	ctx context.Context,
	session *host.Session,
	scope memy.Scope,
) (memy.RevisionRef, memy.RevisionRef, string, error) {
	var none memy.RevisionRef
	selected, err := session.Seed(ctx, scope, "fact", "canonical knowledge, not an instruction")
	if err != nil {
		return none, none, "", err
	}
	omitted, err := session.Seed(ctx, scope, "detail", strings.Repeat("long background ", bodyLimit))
	if err != nil {
		return none, none, "", err
	}
	fence, result, err := session.Prepare(ctx, scope, []memy.RevisionRef{selected, omitted}, bodyLimit)
	if err != nil {
		return none, none, "", err
	}
	key, err := session.Persist(ctx, fence, "conversation/checkpoint", result)
	return selected, omitted, key, err
}
