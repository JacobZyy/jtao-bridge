package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema.sql
var schema string

type Store struct {
	db           *sql.DB
	syncLockPath string
}

// Open opens a SQLite file. An empty path uses the configured database path.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		var err error
		path, err = config.DBPath()
		if err != nil {
			return nil, err
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory for %q: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open database file %q: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close database file %q: %w", path, err)
	}

	options := url.Values{
		"mode":         {"rw"},
		"_pragma":      {"busy_timeout(5000)", "foreign_keys(ON)"},
		"_time_format": {"sqlite"},
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: options.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite database %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := initialize(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize SQLite database %q: %w", path, err)
	}
	return &Store{db: db, syncLockPath: path + ".sync.lock"}, nil
}

// The modification time signals a reset to other processes without a write
// transaction on the board. Use an explicit timestamp even for a new file,
// since the filesystem's creation timestamp may have a coarser clock.
func (s *Store) SignalMeegleSync() error {
	now := time.Now()
	if err := os.Chtimes(s.syncLockPath, now, now); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(s.syncLockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		if err := f.Close(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	return os.Chtimes(s.syncLockPath, now, now)
}

func (s *Store) MeegleSyncSignal() time.Time {
	if info, err := os.Stat(s.syncLockPath); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

// LockMeegleSync serializes CLI, MCP and serve processes sharing this board.
// A separate empty SQLite file gives us a crash-safe, portable advisory lock
// without holding a write transaction on the board during network calls.
func (s *Store) LockMeegleSync(ctx context.Context) (func(), error) {
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(s.syncLockPath), RawQuery: "_txlock=immediate&_pragma=busy_timeout(100)"}
	lock, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	for ctx.Err() == nil {
		// Keep the lock through cancellation until the sync has actually stopped.
		tx, err := lock.Begin()
		if err == nil {
			return func() {
				_ = tx.Rollback()
				_ = lock.Close()
			}, nil
		}
		var busy *sqlite.Error
		if !errors.As(err, &busy) || busy.Code() != sqlite3.SQLITE_BUSY {
			_ = lock.Close()
			return nil, fmt.Errorf("lock Meegle sync: %w", err)
		}
	}
	_ = lock.Close()
	return nil, ctx.Err()
}

func initialize(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return fmt.Errorf("enable WAL mode: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("expected WAL journal mode, got %q", mode)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("create tables: %w", err)
	}
	// CREATE TABLE IF NOT EXISTS leaves existing tables untouched. Check each
	// column independently so older and partially upgraded boards both work.
	for _, column := range []struct{ table, name, definition string }{
		{"bug_cards", "root_cause_draft", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "solution_draft", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "root_cause_final", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "solution_final", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "meegle_story_id", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "meegle_story_name", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "project_id", "TEXT NOT NULL DEFAULT ''"},
		{"bug_cards", "assist_only", "INTEGER NOT NULL DEFAULT 0"},
		{"bug_cards", "operator_names", "TEXT NOT NULL DEFAULT '[]'"},
		{"bug_cards", "matched_repos", "TEXT NOT NULL DEFAULT '[]'"},
		{"bug_projects", "archived", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)",
			column.table, column.name).Scan(&exists); err != nil {
			return fmt.Errorf("inspect %s.%s: %w", column.table, column.name, err)
		}
		if !exists {
			stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", column.table, column.name, column.definition)
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("add %s.%s: %w", column.table, column.name, err)
			}
		}
	}
	var legacy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('bug_projects') WHERE name='meegle_resolve_field_key')`).Scan(&legacy); err != nil {
		return err
	}
	if legacy {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE bug_projects DROP COLUMN meegle_resolve_field_key`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Close() error {
	return s.db.Close()
}

type scanner interface {
	Scan(...any) error
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryAll[T any](ctx context.Context, db queryer, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := []T{}
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Store) changedRows(ctx context.Context, statement string, args ...any) (int64, error) {
	result, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) execExisting(ctx context.Context, statement string, args ...any) error {
	count, err := s.changedRows(ctx, statement, args...)
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

type jsonStrings = jsonArray[string]
type jsonArray[T any] []T

func (values jsonArray[T]) Value() (driver.Value, error) {
	data, err := json.Marshal(values)
	return string(data), err
}

func (values *jsonArray[T]) Scan(src any) error {
	text, ok := src.(string)
	if !ok {
		return fmt.Errorf("expected SQLite JSON text, got %T", src)
	}
	return json.Unmarshal([]byte(text), values)
}

func timestampOrNow(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now().UTC()
	}
	return value.UTC()
}

func createTimestamps(createdAt, updatedAt time.Time) (time.Time, time.Time) {
	createdAt = timestampOrNow(createdAt)
	if updatedAt.IsZero() {
		return createdAt, createdAt
	}
	return createdAt, updatedAt.UTC()
}
