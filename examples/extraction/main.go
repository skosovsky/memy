// Command extraction lets an application extract facts from new events only and
// compares that with reading the whole dialogue. No model is called.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	directory, err := os.MkdirTemp("", "memy-extraction-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	fmt.Printf("%-32s %5s %6s %8s %8s %5s %7s %9s %9s %5s\n", "mode", "calls", "bytes", "repeated",
		"longest", "found", "missing", "no except", "suggested", "saved")
	for i, m := range modes() {
		r, err := measure(ctx, directory, i, m)
		if err != nil {
			return fmt.Errorf("%s: %w", m.name, err)
		}
		fmt.Printf("%-32s %5d %6d %8d %8s %5d %7d %9d %9d %5d\n", r.name, r.calls, r.bytes, r.repeated,
			r.longest, r.found, r.missing, r.withoutExcept, r.suggested, r.saved)
	}
	return nil
}
