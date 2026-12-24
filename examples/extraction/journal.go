package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3" // Registers the optional example driver.

	"github.com/skosovsky/memy"
)

var (
	errIdle    = errors.New("extraction: no batch is due")
	errGap     = errors.New("extraction: an earlier event has not arrived")
	errMoved   = errors.New("extraction: the batch is no longer open")
	errForeign = errors.New("extraction: the source is outside the batch")
)

const (
	stateOpen = "open"
	stateDone = "done"
)

// Key is the identity that the application gives to an event. A corrected event
// keeps its ID, gets another revision and takes the next place in the session.
type Key struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

// Session is one dialogue. Event IDs are unique only inside it.
type Session struct {
	Scope memy.Scope
	ID    string
}

func (s Session) key() string { return s.Scope.Key() + "/" + digest(s.ID) }

// SourceID names an event for memy. Forget selects a source by this ID, so two
// sessions of one scope must not share it.
func (s Session) SourceID(event string) string { return "event/" + digest(s.ID, event) }

func digest(parts ...string) string {
	raw, _ := json.Marshal(parts) // a list of strings always has a JSON form
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Message is one event as the extractor sees it.
type Message[E any] struct {
	Key   Key `json:"key"`
	Value E   `json:"value"`
}

// Input is the exact request of one extraction. Earlier holds events that were
// already processed and only help to read the new ones.
type Input[E any] struct {
	Session string       `json:"session"`
	Earlier []Message[E] `json:"earlier"`
	New     []Message[E] `json:"new"`
}

// Batch is a fixed range of a session. A repeated call gets the same one.
type Batch[E any] struct {
	Session Session
	Job     memy.ExtractionJob
	Input   Input[E]
	First   int64
	Last    int64
}

// Window decides when a batch is due.
type Window struct {
	Quiet     time.Duration // no new event for this long
	MaxWait   time.Duration // the oldest event waits no longer than this
	MaxEvents int
	Earlier   int // processed events repeated for context
}

// Journal is the application's own store of events and positions. It is not a
// part of memy and keeps its data in a separate file.
type Journal[E any] struct {
	db       *sql.DB
	identify func(E) Key
	codec    memy.JSONCodec[E]
}

// OpenJournal opens the file. The application says how to identify its events.
func OpenJournal[E any](ctx context.Context, path string, identify func(E) Key) (*Journal[E], error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: absolute}).String() +
		"?_busy_timeout=5000&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate&_secure_delete=on"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS events (
 session TEXT NOT NULL, sequence INTEGER NOT NULL, id TEXT NOT NULL, revision TEXT NOT NULL,
 digest TEXT NOT NULL, body BLOB, received INTEGER NOT NULL,
 PRIMARY KEY(session,sequence), UNIQUE(session,id,revision));
CREATE TABLE IF NOT EXISTS withdrawn (session TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(session,id));
CREATE TABLE IF NOT EXISTS positions (
 session TEXT PRIMARY KEY, position INTEGER NOT NULL, attempt INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS batches (
 operation TEXT PRIMARY KEY, session TEXT NOT NULL, since INTEGER NOT NULL, first INTEGER NOT NULL,
 last INTEGER NOT NULL, provider TEXT NOT NULL, purpose TEXT NOT NULL, state TEXT NOT NULL,
 claimed INTEGER NOT NULL DEFAULT 0, proposals TEXT NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS one_open ON batches(session) WHERE state='open';`); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Journal[E]{db: db, identify: identify}, nil
}

// Close closes the file.
func (j *Journal[E]) Close() error { return j.db.Close() }

func (j *Journal[E]) update(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Append stores an event at its place in the session. Places start at 1 and are
// given by the dialogue, so a lost event leaves a visible gap. The same event
// can arrive many times. Other content under a known key is a conflict.
func (j *Journal[E]) Append(ctx context.Context, s Session, sequence int64, event E, now time.Time) error {
	if err := s.Scope.Validate(); err != nil {
		return err
	}
	key := j.identify(event)
	if s.ID == "" || key.ID == "" || key.Revision == "" || sequence < 1 {
		return memy.ErrInvalid
	}
	body, err := j.codec.Encode(event)
	if err != nil {
		return err
	}
	sum := digest(string(body))
	return j.update(ctx, func(tx *sql.Tx) error {
		var gone bool
		if err := tx.QueryRowContext(
			ctx,
			"SELECT EXISTS(SELECT 1 FROM withdrawn WHERE session=? AND id=?)",
			s.key(),
			key.ID,
		).Scan(&gone); err != nil {
			return err
		}
		if gone {
			// The place is taken, the content is not stored again.
			body, sum = nil, ""
		}
		added, err := tx.ExecContext(ctx, `INSERT INTO events(session,sequence,id,revision,digest,body,received)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			s.key(), sequence, key.ID, key.Revision, sum, body, now.UnixNano())
		if err != nil {
			return err
		}
		count, err := added.RowsAffected()
		if err != nil {
			return err
		}
		if count == 1 {
			// A correction replaces the revision that an open batch would cite.
			return releaseWith(ctx, tx, s, key.ID)
		}
		var same bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events
 WHERE session=? AND sequence=? AND id=? AND revision=? AND digest=?)`,
			s.key(), sequence, key.ID, key.Revision, sum).Scan(&same); err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("event at place %d differs from the stored one: %w", sequence, memy.ErrConflict)
		}
		return nil
	})
}

type row struct {
	sequence, received int64
	key                Key
	body               []byte
}

func rows(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]row, error) {
	found, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	var result []row
	for found.Next() {
		var r row
		if err = found.Scan(&r.sequence, &r.received, &r.key.ID, &r.key.Revision, &r.body); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, found.Err()
}

// Next returns the open batch of the session or fixes a new one when it is due.
// The range, the operation ID and the provider version are stored before any
// call to the provider.
func (j *Journal[E]) Next(
	ctx context.Context, s Session, provider, purpose string, w Window, now time.Time,
) (Batch[E], error) {
	if w.MaxEvents < 1 || w.Earlier < 0 {
		return Batch[E]{}, memy.ErrInvalid
	}
	batch := Batch[E]{Session: s, Job: memy.ExtractionJob{ProviderVersion: provider, Purpose: purpose}}
	err := j.update(ctx, func(tx *sql.Tx) error {
		var since int64
		var oldProvider, oldPurpose string
		err := tx.QueryRowContext(ctx,
			"SELECT operation,since,first,last,provider,purpose FROM batches WHERE session=? AND state=?",
			s.key(), stateOpen).
			Scan(&batch.Job.OperationID, &since, &batch.First, &batch.Last, &oldProvider, &oldPurpose)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			since, err = j.fix(ctx, tx, &batch, w, now)
		case err == nil && (oldProvider != provider || oldPurpose != purpose):
			err = fmt.Errorf("the open batch belongs to provider %q: %w", oldProvider, memy.ErrConflict)
		}
		if err != nil {
			return err
		}
		return j.load(ctx, tx, &batch, since)
	})
	if err != nil {
		return Batch[E]{}, err
	}
	return batch, nil
}

func (j *Journal[E]) fix(
	ctx context.Context, tx *sql.Tx, batch *Batch[E], w Window, now time.Time,
) (int64, error) {
	key := batch.Session.key()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO positions(session,position,attempt) VALUES(?,0,0) ON CONFLICT DO NOTHING", key); err != nil {
		return 0, err
	}
	var position, attempt int64
	if err := tx.QueryRowContext(ctx, "SELECT position,attempt FROM positions WHERE session=?", key).
		Scan(&position, &attempt); err != nil {
		return 0, err
	}
	waiting, err := rows(ctx, tx, `SELECT sequence,received,id,revision,body FROM events
 WHERE session=? AND sequence>? ORDER BY sequence LIMIT ?`, key, position, w.MaxEvents)
	if err != nil {
		return 0, err
	}
	if waiting, err = due(waiting, position, w, now); err != nil {
		return 0, err
	}
	batch.First, batch.Last = position+1, waiting[len(waiting)-1].sequence
	since := max(1, batch.First-int64(w.Earlier))
	batch.Job.OperationID = "extract/" + digest(key, fmt.Sprint(batch.First, batch.Last, attempt))
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO batches(operation,session,since,first,last,provider,purpose,state,proposals)
 VALUES(?,?,?,?,?,?,?,?,'[]')`,
		batch.Job.OperationID,
		key,
		since,
		batch.First,
		batch.Last,
		batch.Job.ProviderVersion,
		batch.Job.Purpose,
		stateOpen,
	)
	return since, err
}

// due cuts the waiting events at the first gap and applies the window.
func due(waiting []row, position int64, w Window, now time.Time) ([]row, error) {
	if len(waiting) == 0 {
		return nil, errIdle
	}
	for i, event := range waiting {
		if event.sequence != position+int64(i)+1 {
			waiting = waiting[:i]
			break
		}
	}
	if len(waiting) == 0 {
		return nil, errGap
	}
	oldest, newest := waiting[0].received, waiting[0].received
	for _, event := range waiting {
		oldest, newest = min(oldest, event.received), max(newest, event.received)
	}
	if len(waiting) < w.MaxEvents && now.Sub(time.Unix(0, newest)) < w.Quiet &&
		now.Sub(time.Unix(0, oldest)) < w.MaxWait {
		return nil, errIdle
	}
	return waiting, nil
}

func (j *Journal[E]) load(ctx context.Context, tx *sql.Tx, batch *Batch[E], since int64) error {
	// Only the last known revision of an event is a valid source.
	found, err := rows(ctx, tx, `SELECT sequence,received,id,revision,body FROM events
 WHERE session=? AND sequence BETWEEN ? AND ? AND body IS NOT NULL AND NOT EXISTS(
 SELECT 1 FROM events later WHERE later.session=events.session AND later.id=events.id
 AND later.sequence>events.sequence) ORDER BY sequence`,
		batch.Session.key(), since, batch.Last)
	if err != nil {
		return err
	}
	batch.Input = Input[E]{Session: batch.Session.ID, Earlier: []Message[E]{}, New: []Message[E]{}}
	for _, event := range found {
		value, err := j.codec.Decode(event.body)
		if err != nil {
			return err
		}
		message := Message[E]{Key: event.key, Value: value}
		if event.sequence < batch.First {
			batch.Input.Earlier = append(batch.Input.Earlier, message)
		} else {
			batch.Input.New = append(batch.Input.New, message)
		}
	}
	return nil
}

// Finish moves the position past the batch and keeps the proposal IDs for the
// review. Only the first of several workers succeeds. Without proposals it
// records that the application decided to go on.
func (j *Journal[E]) Finish(ctx context.Context, batch Batch[E], proposals []string) error {
	return j.finish(ctx, batch, proposals, true)
}

// claim notes that a worker is about to save facts of the batch in memy. From
// then on an empty answer of another worker cannot finish the batch. A batch
// that is already finished gives no claim, so its late facts are not saved.
func (j *Journal[E]) claim(ctx context.Context, batch Batch[E]) error {
	return j.update(ctx, func(tx *sql.Tx) error {
		return one(tx.ExecContext(ctx,
			"UPDATE batches SET claimed=1 WHERE operation=? AND session=? AND state=?",
			batch.Job.OperationID, batch.Session.key(), stateOpen))
	})
}

func (j *Journal[E]) finish(ctx context.Context, batch Batch[E], proposals []string, evenClaimed bool) error {
	if proposals == nil {
		proposals = []string{}
	}
	raw, err := json.Marshal(proposals)
	if err != nil {
		return err
	}
	return j.update(ctx, func(tx *sql.Tx) error {
		if err := one(tx.ExecContext(ctx,
			"UPDATE batches SET state=?,proposals=? WHERE operation=? AND session=? AND state=? AND (claimed=0 OR ?)",
			stateDone, string(raw), batch.Job.OperationID, batch.Session.key(), stateOpen, evenClaimed)); err != nil {
			return err
		}
		return one(tx.ExecContext(ctx, "UPDATE positions SET position=? WHERE session=? AND position=?",
			batch.Last, batch.Session.key(), batch.First-1))
	})
}

func one(changed sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := changed.RowsAffected()
	if err == nil && count != 1 {
		return errMoved
	}
	return err
}

// Release drops the open batch. The same events get another operation ID, so
// the provider is called again.
func (j *Journal[E]) Release(ctx context.Context, batch Batch[E]) error {
	return j.update(ctx, func(tx *sql.Tx) error {
		return release(ctx, tx, batch.Session, batch.Job.OperationID)
	})
}

func release(ctx context.Context, tx *sql.Tx, s Session, operation string) error {
	if err := one(tx.ExecContext(ctx, "DELETE FROM batches WHERE operation=? AND session=? AND state=?",
		operation, s.key(), stateOpen)); err != nil {
		return err
	}
	return one(tx.ExecContext(ctx, "UPDATE positions SET attempt=attempt+1 WHERE session=?", s.key()))
}

// Withdraw erases every revision of an event and forgets its content. An open
// batch that contains the event is released. Call it before Forget in memy.
func (j *Journal[E]) Withdraw(ctx context.Context, s Session, id string) error {
	return j.update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO withdrawn(session,id) VALUES(?,?) ON CONFLICT DO NOTHING", s.key(), id); err != nil {
			return err
		}
		if err := releaseWith(ctx, tx, s, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			"UPDATE events SET body=NULL,digest='' WHERE session=? AND id=?", s.key(), id)
		return err
	})
}

// releaseWith releases the open batch when it contains the text of the event.
func releaseWith(ctx context.Context, tx *sql.Tx, s Session, id string) error {
	var operation string
	err := tx.QueryRowContext(ctx, `SELECT operation FROM batches WHERE session=? AND state=? AND EXISTS(
 SELECT 1 FROM events WHERE events.session=batches.session AND id=? AND body IS NOT NULL
 AND sequence BETWEEN since AND last)`,
		s.key(), stateOpen, id).Scan(&operation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return release(ctx, tx, s, operation)
}

// Position is the place of the last processed event.
func (j *Journal[E]) Position(ctx context.Context, s Session) (int64, error) {
	var position int64
	err := j.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(position),0) FROM positions WHERE session=?", s.key()).
		Scan(&position)
	return position, err
}

// Proposals returns the IDs saved by finished batches. They wait for a decision
// of the application, a finished batch approves nothing.
func (j *Journal[E]) Proposals(ctx context.Context, s Session) ([]string, error) {
	found, err := j.db.QueryContext(ctx,
		"SELECT proposals FROM batches WHERE session=? AND state=? ORDER BY first", s.key(), stateDone)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	var result []string
	for found.Next() {
		var raw string
		var ids []string
		if err = found.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &ids); err != nil {
			return nil, err
		}
		result = append(result, ids...)
	}
	return result, found.Err()
}
