// Package store holds the SQLite data layer: users, sessions, EDS records and
// their audit history. Every query is parameterised; user input is never
// concatenated into SQL.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (no cgo)
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store wraps the database handle.
type Store struct {
	DB *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    username             TEXT    NOT NULL UNIQUE COLLATE NOCASE,
    first_name           TEXT    NOT NULL DEFAULT '',
    last_name            TEXT    NOT NULL DEFAULT '',
    email                TEXT    NOT NULL DEFAULT '',
    password_hash        TEXT    NOT NULL,
    is_admin             INTEGER NOT NULL DEFAULT 0,
    is_active            INTEGER NOT NULL DEFAULT 1,
    must_change_password INTEGER NOT NULL DEFAULT 0,
    last_login           INTEGER,
    created_at           INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT    PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL,
    flash      TEXT    NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

CREATE TABLE IF NOT EXISTS records (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    component   TEXT    NOT NULL,
    vhx_image   TEXT    NOT NULL DEFAULT '',
    vhx_remark  TEXT    NOT NULL DEFAULT '',
    eds_image   TEXT    NOT NULL DEFAULT '',
    eds_remark  TEXT    NOT NULL DEFAULT '',
    remark      TEXT    NOT NULL DEFAULT '',
    created_by  INTEGER REFERENCES users(id) ON DELETE SET NULL,
    modified_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
    created_at  INTEGER NOT NULL,
    modified_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_records_component ON records(component);
CREATE INDEX IF NOT EXISTS idx_records_created ON records(created_at);

CREATE TABLE IF NOT EXISTS record_history (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    record_id  INTEGER REFERENCES records(id) ON DELETE SET NULL,
    record_ref INTEGER NOT NULL,
    component  TEXT    NOT NULL,
    action     TEXT    NOT NULL CHECK (action IN ('create', 'update', 'delete')),
    user_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
    username   TEXT    NOT NULL,
    timestamp  INTEGER NOT NULL,
    changes    TEXT    NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS idx_history_ref ON record_history(record_ref);
CREATE INDEX IF NOT EXISTS idx_history_ts ON record_history(timestamp);

-- The audit trail is append-only, even for someone with direct SQL access
-- through the application: updates and deletes are refused.
CREATE TRIGGER IF NOT EXISTS history_no_update BEFORE UPDATE OF record_ref, component, action, username, timestamp, changes ON record_history
BEGIN SELECT RAISE(ABORT, 'record_history is read-only'); END;
CREATE TRIGGER IF NOT EXISTS history_no_delete BEFORE DELETE ON record_history
BEGIN SELECT RAISE(ABORT, 'record_history is read-only'); END;
`

// Open opens (and creates if needed) the SQLite database at path.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path)
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite allows a single writer anyway, and this avoids
	// SQLITE_BUSY between our own goroutines. Fine for a team-sized app.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{DB: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// Tx runs fn in a transaction, committing if it returns nil.
func (s *Store) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Now is the clock used for timestamps (overridable in tests).
var Now = func() time.Time { return time.Now().UTC() }

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// likePattern turns user text into a LIKE pattern that matches it literally
// anywhere in the column (use with ESCAPE '\').
func likePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

// Page is one page of a paginated result.
type Page struct {
	Number   int
	Size     int
	Count    int
	NumPages int
}

// NewPage clamps the requested page number like Django's Paginator.get_page.
func NewPage(requested string, size, count int) Page {
	num := 1
	fmt.Sscanf(requested, "%d", &num)
	pages := (count + size - 1) / size
	if pages < 1 {
		pages = 1
	}
	if num < 1 {
		num = 1
	}
	if num > pages {
		num = pages
	}
	return Page{Number: num, Size: size, Count: count, NumPages: pages}
}

func (p Page) Offset() int     { return (p.Number - 1) * p.Size }
func (p Page) HasPrev() bool   { return p.Number > 1 }
func (p Page) HasNext() bool   { return p.Number < p.NumPages }
func (p Page) PrevNumber() int { return p.Number - 1 }
func (p Page) NextNumber() int { return p.Number + 1 }
func (p Page) StartIndex() int {
	if p.Count == 0 {
		return 0
	}
	return p.Offset() + 1
}
func (p Page) EndIndex() int {
	if e := p.Offset() + p.Size; e < p.Count {
		return e
	}
	return p.Count
}

// Window returns the page numbers shown around the current page (±2).
func (p Page) Window() []int {
	var out []int
	for n := max(1, p.Number-2); n <= min(p.NumPages, p.Number+2); n++ {
		out = append(out, n)
	}
	return out
}
