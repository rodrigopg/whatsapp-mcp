package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	sqlite3 "github.com/mattn/go-sqlite3"
)

const (
	messageIndexBatchSize = 500
	messageIndexPause     = 25 * time.Millisecond
	messageIndexIdle      = 5 * time.Second
	// With more candidates than this, walking the messages from the newest one finds a page sooner.
	messageIndexMaxCandidates = 5000
)

// Trigrams of the accent-stripped text. contentless_delete lets a row be removed without its old text.
const messageIndexColumns = `fts5(content, content='', contentless_delete=1, tokenize='trigram')`

// The triggers only note which rows changed, in an ordinary table. They never touch FTS5, so a
// bridge or a Python whose SQLite lacks it can still write to messages.
const messageIndexSchema = `
	CREATE VIRTUAL TABLE messages_trigram USING ` + messageIndexColumns + `;
	CREATE TABLE IF NOT EXISTS messages_to_index (message_rowid INTEGER PRIMARY KEY);
	CREATE TRIGGER IF NOT EXISTS messages_to_index_insert AFTER INSERT ON messages
	BEGIN
		INSERT INTO messages_to_index SELECT new.rowid
			WHERE NOT EXISTS (SELECT 1 FROM messages_to_index WHERE message_rowid = new.rowid);
	END;
	CREATE TRIGGER IF NOT EXISTS messages_to_index_delete AFTER DELETE ON messages
	BEGIN
		INSERT INTO messages_to_index SELECT old.rowid
			WHERE NOT EXISTS (SELECT 1 FROM messages_to_index WHERE message_rowid = old.rowid);
	END;
	CREATE TRIGGER IF NOT EXISTS messages_to_index_update AFTER UPDATE OF content, rowid ON messages
	BEGIN
		INSERT INTO messages_to_index SELECT old.rowid
			WHERE NOT EXISTS (SELECT 1 FROM messages_to_index WHERE message_rowid = old.rowid);
		INSERT INTO messages_to_index SELECT new.rowid
			WHERE NOT EXISTS (SELECT 1 FROM messages_to_index WHERE message_rowid = new.rowid);
	END;
	INSERT INTO messages_to_index SELECT rowid FROM messages
		WHERE rowid NOT IN (SELECT message_rowid FROM messages_to_index);
`

// An earlier revision of this feature had triggers that wrote to FTS5 directly.
const dropOldMessageFTSTriggers = `
	DROP TRIGGER IF EXISTS messages_fts_insert;
	DROP TRIGGER IF EXISTS messages_fts_update;
	DROP TRIGGER IF EXISTS messages_fts_delete;
`

// sqliteLacks reports an error from SQL that this SQLite build cannot run or a table it does not have.
func sqliteLacks(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code == sqlite3.ErrError
}

// initMessageIndex reports whether this SQLite build can keep the index.
func initMessageIndex(db *sql.DB) (bool, error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	// Lock before reading the schema: upgrading a read transaction can bypass busy_timeout.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return false, err
	}
	defer conn.ExecContext(ctx, `ROLLBACK`)
	if _, err := conn.ExecContext(ctx, dropOldMessageFTSTriggers); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.message_index_probe USING `+messageIndexColumns); err != nil {
		if !sqliteLacks(err) {
			return false, err
		}
		_, err = conn.ExecContext(ctx, `COMMIT`)
		return false, err
	}
	var exists bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.sqlite_master WHERE name = 'messages_trigram')`).Scan(&exists); err != nil {
		return false, err
	}
	schema := `DROP TABLE temp.message_index_probe;
		DROP TABLE IF EXISTS messages_fts;
		DROP TABLE IF EXISTS message_fts_state;`
	if !exists {
		schema += messageIndexSchema
	}
	if _, err := conn.ExecContext(ctx, schema); err != nil {
		return false, err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err == nil, err
}

// Messages the index cannot rule out: its matches, plus the rows still waiting to be indexed.
const messageIndexCandidates = `SELECT rowid FROM messages_trigram WHERE messages_trigram MATCH ?
	UNION ALL SELECT message_rowid FROM messages_to_index`

// messageIndexNarrows reports whether the index exists and leaves few enough candidates to be worth using.
func messageIndexNarrows(db *sql.DB, match string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM (`+messageIndexCandidates+` LIMIT ?)`, match, messageIndexMaxCandidates+1).Scan(&n)
	if err != nil && !sqliteLacks(err) {
		return false, err
	}
	return err == nil && n <= messageIndexMaxCandidates, nil
}

// indexMessageBatch moves up to messageIndexBatchSize changed rows into the index and returns how many.
func indexMessageBatch(ctx context.Context, db *sql.DB) (int, error) {
	var waiting bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages_to_index)`).Scan(&waiting); err != nil || !waiting {
		return 0, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT q.message_rowid, m.content
		FROM messages_to_index q LEFT JOIN messages m ON m.rowid = q.message_rowid
		ORDER BY q.message_rowid LIMIT ?`, messageIndexBatchSize)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type changedRow struct {
		rowid   int64
		content sql.NullString
	}
	var changed []changedRow
	for rows.Next() {
		var row changedRow
		if err := rows.Scan(&row.rowid, &row.content); err != nil {
			return 0, err
		}
		changed = append(changed, row)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, row := range changed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages_trigram WHERE rowid = ?`, row.rowid); err != nil {
			return 0, err
		}
		if row.content.String != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages_trigram(rowid, content) VALUES (?, ?)`,
				row.rowid, stripAccents(row.content.String)); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages_to_index WHERE message_rowid = ?`, row.rowid); err != nil {
			return 0, err
		}
	}
	return len(changed), tx.Commit()
}

func (store *MessageStore) startMessageIndexer() {
	ctx, cancel := context.WithCancel(context.Background())
	store.indexCancel = cancel
	store.indexDone = make(chan struct{})
	go func() {
		defer close(store.indexDone)
		for {
			n, err := indexMessageBatch(ctx, store.db)
			if ctx.Err() != nil {
				return
			}
			pause := messageIndexIdle
			if n == messageIndexBatchSize {
				pause = messageIndexPause
			}
			if err != nil {
				var sqliteErr sqlite3.Error
				if !errors.As(err, &sqliteErr) || (sqliteErr.Code != sqlite3.ErrBusy && sqliteErr.Code != sqlite3.ErrLocked) {
					fmt.Printf("Message index stopped until the next restart: %v; search stays complete but gets slower\n", err)
					return
				}
				pause = messageIndexPause
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
		}
	}()
}

// trigramQuery returns an FTS5 query that every match of LIKE '%query%' satisfies, or "" when the
// index cannot narrow the search: it needs a run of three characters without a wildcard.
func trigramQuery(query string) string {
	query = stripAccents(query)
	if !utf8.ValidString(query) || strings.ContainsRune(query, 0) {
		return ""
	}
	var terms []string
	for _, literal := range strings.FieldsFunc(query, func(r rune) bool { return r == '%' || r == '_' }) {
		if utf8.RuneCountInString(literal) >= 3 {
			terms = append(terms, `"`+strings.ReplaceAll(literal, `"`, `""`)+`"`)
		}
	}
	return strings.Join(terms, " ")
}
