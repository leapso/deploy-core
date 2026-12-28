// Package store opens the SQLite database (pure Go driver, no cgo) and offers the few
// common helpers. Queries live in the packages that use them.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var ErrNotFound = errors.New("not found")

type Store struct{ DB *sql.DB }

// fold(text): lowercase for search, accents included (LIKE only knows ASCII).
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("fold", 1, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		if s, ok := a[0].(string); ok {
			return strings.ToLower(s), nil
		}
		return a[0], nil
	})
}

// OpenSQLite opens an SQLite file with the common settings.
func OpenSQLite(path string) (*sql.DB, error) {
	// Closed to the other accounts of the machine. SQLite reuses these permissions for -wal and -shm.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(f.Chmod(0o600), f.Close()); err != nil {
		return nil, err
	}
	// WAL: reads during writes. _txlock=immediate avoids SQLITE_BUSY when a transaction
	// goes from reading to writing.
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

// Open opens (or creates) the database and applies the migrations.
func Open(path string) (*Store, error) {
	db, err := OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var current int
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	entries, err := migrationsFS.ReadDir("migrations") // sorted by name: NNN_description.sql
	if err != nil {
		return err
	}
	for _, e := range entries {
		v, err := strconv.Atoi(strings.SplitN(e.Name(), "_", 2)[0])
		if err != nil {
			return fmt.Errorf("bad migration name %q", e.Name())
		}
		if v <= current {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return err
		}
		err = s.Tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, string(body)); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES (?)`, v)
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", e.Name(), err)
		}
	}
	return nil
}

// Tx runs f in a transaction.
func (s *Store) Tx(ctx context.Context, f func(tx *sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Exec runs a query and ignores the result.
func (s *Store) Exec(ctx context.Context, q string, args ...any) error {
	_, err := s.DB.ExecContext(ctx, q, args...)
	return err
}

// Scanner = sql.Row or sql.Rows.
type Scanner interface{ Scan(...any) error }

// Query reads all rows with scan.
func Query[T any](ctx context.Context, db *sql.DB, scan func(Scanner) (T, error), q string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Get reads one row (ErrNotFound if missing).
func Get[T any](ctx context.Context, db *sql.DB, scan func(Scanner) (T, error), q string, args ...any) (T, error) {
	v, err := scan(db.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}

func IsUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// --- Dates and booleans ---

func Now() time.Time { return time.Now().UTC() }

// TS: fixed width (milliseconds) so that text order matches time order.
func TS(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// String reads a text column.
func String(sc Scanner) (v string, err error) {
	err = sc.Scan(&v)
	return v, err
}

func TSPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return TS(*t)
}

func Time(s string) time.Time { t, _ := time.Parse(time.RFC3339Nano, s); return t }

func TimePtr(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t := Time(ns.String)
	return &t
}

func JSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// --- Key/value settings ---

func (s *Store) Setting(ctx context.Context, key, def string) string {
	var v string
	if err := s.DB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v); err != nil {
		return def
	}
	return v
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	return s.Exec(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
}

// --- API keys ---
// 256 bits of entropy: a plain SHA-256 is enough for storage.

func hashKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

func GenerateAPIKey() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "dk_" + base64.RawURLEncoding.EncodeToString(b)
}

func (s *Store) HasAPIKey(ctx context.Context) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_keys WHERE expires_at IS NULL`).Scan(&n)
	return n > 0, err
}

// SetAPIKey stores a new key; the previous ones expire after grace (0 = right away).
func (s *Store) SetAPIKey(ctx context.Context, id, key string, grace time.Duration) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if grace > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET expires_at = ? WHERE expires_at IS NULL`, TS(Now().Add(grace))); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE expires_at < ?`, TS(Now())); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO api_keys (id, hash, created_at) VALUES (?,?,?)`, id, hashKey(key), TS(Now()))
		return err
	})
}

func (s *Store) CheckAPIKey(ctx context.Context, key string) (bool, error) {
	hashes, err := Query(ctx, s.DB, String,
		`SELECT hash FROM api_keys WHERE expires_at IS NULL OR expires_at > ?`, TS(Now()))
	if err != nil {
		return false, err
	}
	want, ok := hashKey(key), false
	for _, h := range hashes {
		if subtle.ConstantTimeCompare([]byte(h), []byte(want)) == 1 {
			ok = true
		}
	}
	return ok, nil
}
