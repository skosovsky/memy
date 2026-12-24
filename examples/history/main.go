// Command history reads two versions of one explanation by two dates.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/store/memory"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	store := memory.New()
	h, err := newHost(store)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	return errors.Join(h.show(ctx), store.Close())
}

// story records the first explanation on 1 December and its correction on the 4th.
func (h host) story(ctx context.Context) error {
	for _, step := range []struct {
		on   time.Time
		text draft
	}{
		{on("2026-12-01"), newDraft("v1", "the deposit was paid", 0, on("2026-12-01"))},
		{on("2026-12-04"), newDraft("v2", "two months were paid at once", 1, on("2026-12-04"))},
	} {
		h.clock.Set(step.on)
		if err := h.sources.Put(h.scope, snapshot(step.text.version)); err != nil {
			return err
		}
		if err := h.publish(ctx, step.text); err != nil {
			return err
		}
	}
	h.clock.Set(on("2026-12-10"))
	return nil
}

func newDraft(version, reason string, expected memy.Version, written time.Time) draft {
	return draft{
		id: version, version: version, text: Explanation{"rent", reason}, expected: expected, written: written,
	}
}

func (h host) show(ctx context.Context) error {
	if err := h.story(ctx); err != nil {
		return err
	}
	for _, known := range []time.Time{on("2026-12-02"), on("2026-12-05")} {
		r, err := h.read(ctx, on("2026-11-15"), known)
		if err != nil {
			return err
		}
		fmt.Printf("November as known on %s: revision %d, %s, snapshot %s\n", known.Format("2 January"),
			r.Revision, r.Payload.Reason, r.Provenance.Sources[0].Reference.Snapshot)
	}
	for _, revision := range []memy.Version{2, 1} {
		if err := h.put(ctx, revision); err != nil {
			return err
		}
		found, err := h.recall(ctx, on("2026-11-15"), on("2026-12-02"))
		if err != nil {
			return err
		}
		fmt.Printf("with revision %d in the index: search as known on 2 December finds %d\n", revision, len(found))
	}
	all, err := h.versions(ctx)
	if err != nil {
		return err
	}
	for _, r := range all {
		fmt.Printf("version %d recorded on %s\n", r.Revision, r.RecordedAt.Format("2 January"))
	}
	// The source of the first text is withdrawn today. The past is closed too.
	source := snapshot("v1").ID
	h.sources.Remove(h.scope, source)
	if err = h.forget(ctx, source); err != nil {
		return err
	}
	_, err = h.read(ctx, on("2026-11-15"), on("2026-12-02"))
	if !errors.Is(err, memy.ErrNotFound) {
		return fmt.Errorf("the withdrawn text is readable: %w", err)
	}
	fmt.Println("after the withdrawal of snapshot v1: not found")
	return nil
}

func (h host) forget(ctx context.Context, source string) error {
	return h.finish(ctx, deletion(source))
}

func deletion(source string) memy.ForgetRequest {
	return memy.ForgetRequest{
		OperationID: "forget-" + source, Selector: memy.Selector{Kind: memy.SelectSource, ID: source},
		Reason: "the snapshot was withdrawn", PolicyVersion: "deletion/v1", Limit: oneCall, MaxBytes: purgeBytes,
	}
}

// finish repeats the same request until the deletion is complete.
func (h host) finish(ctx context.Context, request memy.ForgetRequest) error {
	for {
		receipt, err := h.engine.Forget(ctx, accountant, h.scope, reading, request)
		if err != nil || receipt.State == memy.PurgeComplete {
			return err
		}
	}
}
