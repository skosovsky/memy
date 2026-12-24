package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"

	"github.com/skosovsky/memy"
	"github.com/skosovsky/memy/store/sqlite"
)

type row struct {
	key     string
	version uint64
	data    []byte
}

type partition struct {
	generation uint64
	values     []*row
}

type database map[string]*partition

func connect(path, query string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: absolute, RawQuery: query}
	db, err := sql.Open("sqlite3", dsn.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func readDB(ctx context.Context, path string, version int) (database, error) {
	db, err := connect(path, "mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err = checkLayout(ctx, db); err != nil {
		return nil, err
	}
	var integrity string
	if err = db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return nil, memy.ErrSchema
	}
	var valid int
	const metadata = `SELECT count(*) FROM memy_schema WHERE singleton=1 AND version=? AND length(cursor_secret)=32 AND typeof(cursor_secret)='blob'`
	if err = db.QueryRowContext(ctx, metadata, version).Scan(&valid); err != nil || valid != 1 {
		return nil, memy.ErrSchema
	}
	result := make(database)
	if err = generations(ctx, db, result); err != nil {
		return nil, err
	}
	if err = values(ctx, db, result); err != nil {
		return nil, err
	}
	return result, nil
}

func generations(ctx context.Context, db *sql.DB, result database) error {
	rows, err := db.QueryContext(ctx, "SELECT scope,generation FROM memy_generations")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var count uint64
		if err = rows.Scan(
			&name,
			&count,
		); err != nil || count == 0 || count > uint64(memy.MaxVersion) ||
			result[name] != nil {
			return memy.ErrSchema
		}
		result[name] = &partition{generation: count, values: nil}
	}
	return rows.Err()
}

func values(ctx context.Context, db *sql.DB, result database) error {
	rows, err := db.QueryContext(
		ctx,
		"SELECT scope,key,version,value,typeof(value) FROM memy_values ORDER BY scope,key",
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r row
		var scope, kind string
		if err = rows.Scan(&scope, &r.key, &r.version, &r.data, &kind); err != nil {
			return err
		}
		group := result[scope]
		if group == nil || r.version == 0 || r.version > uint64(memy.MaxVersion) ||
			(kind != "null" && (kind != "blob" || len(r.data) == 0)) {
			return memy.ErrSchema
		}
		group.values = append(group.values, &r)
	}
	return rows.Err()
}

func writeDB(ctx context.Context, path string, data database, progress func(int) error) error {
	store, err := sqlite.Open(ctx, path, sqlite.Options{Fault: nil})
	if err != nil {
		return err
	}
	if err = store.Close(); err != nil {
		return err
	}
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	if err = populate(ctx, path, data, progress); err != nil {
		return err
	}
	if err = standalone(path); err != nil {
		return err
	}
	saved, err := readDB(ctx, path, int(memy.SchemaVersion))
	if err != nil || !reflect.DeepEqual(saved, data) {
		return errors.Join(memy.ErrSchema, err)
	}
	return nil
}

func populate(ctx context.Context, path string, data database, progress func(int) error) error {
	db, err := connect(path, "mode=rw&_synchronous=FULL&_journal_mode=DELETE")
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	count := 0
	for scope, group := range data {
		if _, err = tx.ExecContext(
			ctx,
			"INSERT INTO memy_generations(scope,generation) VALUES(?,?)",
			scope,
			group.generation,
		); err != nil {
			return err
		}
		for _, r := range group.values {
			if _, err = tx.ExecContext(
				ctx,
				"INSERT INTO memy_values(scope,key,version,value) VALUES(?,?,?,?)",
				scope,
				r.key,
				r.version,
				r.data,
			); err != nil {
				return err
			}
			count++
			if progress != nil {
				if err = progress(count); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

// Snapshot files contain only the standalone memy schema. A different layout
// needs its own review, even if the familiar columns could still be read.
func checkLayout(ctx context.Context, db *sql.DB) error {
	const layout = `SELECT
 (SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*')=4
 AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name='memy_live_keys' AND tbl_name='memy_values' AND sql='CREATE INDEX memy_live_keys ON memy_values(scope,key) WHERE value IS NOT NULL')
 AND (SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('memy_schema','memy_values','memy_generations'))=3
 AND (SELECT group_concat(name||':'||upper(type)||[notnull]||pk||hidden,',' ORDER BY cid) FROM pragma_table_xinfo('memy_schema'))='singleton:INTEGER010,version:INTEGER100,cursor_secret:BLOB000'
 AND (SELECT group_concat(name||':'||upper(type)||[notnull]||pk||hidden,',' ORDER BY cid) FROM pragma_table_xinfo('memy_values'))='scope:TEXT110,key:TEXT120,version:INTEGER100,value:BLOB000'
 AND (SELECT group_concat(name||':'||upper(type)||[notnull]||pk||hidden,',' ORDER BY cid) FROM pragma_table_xinfo('memy_generations'))='scope:TEXT110,generation:INTEGER100'
 AND (SELECT count(*) FROM memy_schema)=1
 AND NOT EXISTS(SELECT 1 FROM memy_values WHERE typeof(scope)!='text' OR typeof(key)!='text' OR typeof(version)!='integer' OR typeof(value) NOT IN ('blob','null'))
 AND NOT EXISTS(SELECT 1 FROM memy_generations WHERE typeof(scope)!='text' OR typeof(generation)!='integer')`
	var ok bool
	if err := db.QueryRowContext(ctx, layout).Scan(&ok); err != nil || !ok {
		return memy.ErrSchema
	}
	return nil
}
