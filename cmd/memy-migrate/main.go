// Command memy-migrate transfers a closed, owner-approved v0.4.2 snapshot.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/skosovsky/memy"
)

type approval struct {
	Owner    string       `json:"owner"`
	Snapshot string       `json:"sha256"`
	Scopes   []memy.Scope `json:"scopes"`
	Reviewed time.Time    `json:"reviewed_at"`
	Stopped  bool         `json:"stopped"`
	Resolved bool         `json:"commits_resolved"`
	Current  bool         `json:"revocations_current"`
	Approved bool         `json:"history_approved"`
}

type summary struct {
	Scope      string            `json:"scope"`
	Generation uint64            `json:"generation"`
	Rows       int               `json:"rows"`
	Dropped    []string          `json:"excluded_acceptances"`
	Receipts   map[string]string `json:"receipts"`
	Inventory  string            `json:"inventory"`
}

func main() {
	source := flag.String("source", "", "closed SQLite backup")
	manifest := flag.String("approval", "", "owner-approved JSON manifest")
	dest := flag.String("out", "", "new target file (omit to check only)")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	// Flags after a stray argument are not read, so -out could be lost.
	err := memy.ErrInvalid
	if flag.NArg() == 0 {
		err = run(ctx, *source, *manifest, *dest)
	}
	stop()
	if err != nil {
		// Never print a driver error, row, path or JSON value in the report.
		fmt.Fprintln(os.Stderr, "Migration refused. Keep serving disabled and reconcile the snapshot.")
		os.Exit(1)
	}
}

func run(ctx context.Context, source, manifest, dest string) error {
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	a, err := (memy.JSONCodec[approval]{}).Decode(raw)
	if err != nil {
		return err
	}
	report, err := migrate(ctx, source, dest, a, nil)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

func (a approval) validate() error {
	if strings.TrimSpace(a.Owner) == "" || a.Reviewed.IsZero() || a.Reviewed.After(time.Now()) || !a.Stopped ||
		!a.Resolved ||
		!a.Current ||
		!a.Approved ||
		len(a.Scopes) == 0 {
		return memy.ErrInvalid
	}
	seen := make(map[memy.Scope]bool)
	for _, s := range a.Scopes {
		if s.Validate() != nil || seen[s] {
			return memy.ErrInvalid
		}
		seen[s] = true
	}
	return nil
}

func checksum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err = io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func standalone(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return memy.ErrConflict
		}
	}
	return nil
}

func migrate(ctx context.Context, source, dest string, a approval, progress func(int) error) ([]summary, error) {
	if err := a.validate(); err != nil {
		return nil, err
	}
	if err := frozen(source, dest, a.Snapshot); err != nil {
		return nil, err
	}
	data, err := readDB(ctx, source, oldVersion)
	if err != nil {
		return nil, err
	}
	report, err := convert(ctx, a, data)
	if err != nil {
		return nil, err
	}
	if dest != "" {
		err = publish(ctx, dest, data, progress, func() error { return frozen(source, dest, a.Snapshot) })
	} else {
		err = frozen(source, dest, a.Snapshot)
	}
	if err != nil {
		return nil, err
	}
	return report, nil
}

func frozen(source, dest, expected string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return memy.ErrInvalid
	}
	if dest != "" {
		parent, statErr := os.Stat(filepath.Dir(dest))
		base, baseErr := os.Stat(filepath.Dir(source))
		if statErr != nil || baseErr != nil {
			return memy.ErrInvalid
		}
		if os.SameFile(parent, base) {
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				if strings.EqualFold(filepath.Base(dest), filepath.Base(source)+suffix) {
					return memy.ErrConflict
				}
			}
		}
	}
	if err = standalone(source); err != nil {
		return err
	}
	sum, err := checksum(source)
	if err != nil || sum != expected {
		return memy.ErrConflict
	}
	return nil
}

func publish(ctx context.Context, dest string, data database, progress func(int) error, verify func() error) error {
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return memy.ErrConflict
	}
	dir, err := os.MkdirTemp(filepath.Dir(dest), ".memy-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "verified.db")
	if err = writeDB(ctx, path, data, progress); err != nil {
		return err
	}
	if err = verify(); err != nil {
		return err
	}
	if err = standalone(dest); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// A hard link publishes the fully closed database without replacing a file.
	if err = os.Link(path, dest); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(dest))
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
