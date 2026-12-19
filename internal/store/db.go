package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

var (
	ErrSchemaAhead      = errors.New("database schema version is newer than this binary")
	ErrChecksumMismatch = errors.New("migration checksum mismatch")
)

type Migration struct {
	Version  int
	Name     string
	SQL      string
	Checksum string
}

type DB struct {
	SQL  *sql.DB
	Path string
}

// Open opens a SQLite database with foreign keys and WAL enabled, then runs pending migrations.
func Open(ctx context.Context, dbPath string) (*DB, error) {
	isMemory := dbPath == ":memory:" || strings.HasPrefix(dbPath, "file::memory:")
	if !isMemory {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	dsn := dbPath
	if !strings.Contains(dsn, "?") {
		dsn += "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	}
	if !isMemory {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single-writer serialization prevents SQLITE_BUSY under concurrent HTTP & scheduler writes.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if _, err := sqlDB.ExecContext(ctx, "PRAGMA foreign_keys = ON;"); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("enable foreign_keys: %w", err)
	}

	d := &DB{SQL: sqlDB, Path: dbPath}
	if err := d.Migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) Close() error {
	if d == nil || d.SQL == nil {
		return nil
	}
	return d.SQL.Close()
}

// LocalExclusions protects panel state and storage across all owners.
func (d *DB) LocalExclusions(ctx context.Context, chainID, receiverID string, protected []string) ([]string, error) {
	paths := append([]string{d.Path}, protected...)
	rows, err := d.SQL.QueryContext(ctx, `
		SELECT locator FROM repositories
		UNION ALL SELECT data_dir FROM managed_receivers WHERE id<>?
		UNION ALL SELECT base_dir FROM archive_chains WHERE id<>?`, receiverID, chainID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if filepath.IsAbs(p) {
			paths = append(paths, p)
		}
	}
	return paths, rows.Err()
}

// BackupTo creates a consistent online SQLite snapshot at destPath using VACUUM INTO.
func (d *DB) BackupTo(ctx context.Context, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return err
	}
	_ = os.Remove(destPath)
	escaped := strings.ReplaceAll(destPath, "'", "''")
	_, err := d.SQL.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
	return err
}

func loadMigrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var list []Migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(entry.Name(), "_", 2)
		if len(parts) < 2 {
			return nil, fmt.Errorf("invalid migration filename %q", entry.Name())
		}
		ver, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil, fmt.Errorf("invalid migration version in %q: %w", entry.Name(), err)
		}
		raw, err := fs.ReadFile(migrationFS, "migrations/"+entry.Name())
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		list = append(list, Migration{
			Version:  ver,
			Name:     entry.Name(),
			SQL:      string(raw),
			Checksum: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Version < list[j].Version })
	return list, nil
}

// Migrate validates existing migrations, refuses newer schema versions, backs up before upgrading, and applies pending migrations.
func (d *DB) Migrate(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	if len(migrations) == 0 {
		return nil
	}
	maxKnown := migrations[len(migrations)-1].Version

	_, err = d.SQL.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY NOT NULL,
			name TEXT NOT NULL,
			checksum TEXT NOT NULL,
			applied_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	rows, err := d.SQL.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	applied := make(map[int]string)
	maxApplied := 0
	for rows.Next() {
		var ver int
		var sum string
		if err := rows.Scan(&ver, &sum); err != nil {
			_ = rows.Close()
			return err
		}
		applied[ver] = sum
		if ver > maxApplied {
			maxApplied = ver
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if maxApplied > maxKnown {
		return fmt.Errorf("%w: db=%d binary=%d", ErrSchemaAhead, maxApplied, maxKnown)
	}

	var pending []Migration
	for _, m := range migrations {
		if existingSum, ok := applied[m.Version]; ok {
			if existingSum != m.Checksum {
				return fmt.Errorf("%w: version %d (%s)", ErrChecksumMismatch, m.Version, m.Name)
			}
			continue
		}
		pending = append(pending, m)
	}
	if len(pending) == 0 {
		return nil
	}

	// Create pre-migration consistent backup if upgrading an already-initialized on-disk DB.
	isMemory := d.Path == ":memory:" || strings.HasPrefix(d.Path, "file::memory:")
	if !isMemory && len(applied) > 0 {
		backupPath := fmt.Sprintf("%s.pre-v%d-%d.bak", d.Path, pending[len(pending)-1].Version, time.Now().UTC().Unix())
		if err := d.BackupTo(ctx, backupPath); err != nil {
			return fmt.Errorf("pre-migration backup: %w", err)
		}
	}

	for _, m := range pending {
		tx, err := d.SQL.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", m.Version, err)
		}
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %d (%s): %w", m.Version, m.Name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, name, checksum, applied_at) VALUES(?,?,?,?)`,
			m.Version, m.Name, m.Checksum, NowMillis(),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", m.Version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", m.Version, err)
		}
	}

	return nil
}

// SchemaVersion returns the highest applied migration version.
func (d *DB) SchemaVersion(ctx context.Context) (int, error) {
	var ver sql.NullInt64
	if err := d.SQL.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&ver); err != nil {
		return 0, err
	}
	if !ver.Valid {
		return 0, nil
	}
	return int(ver.Int64), nil
}

// WithTx executes fn inside a SQLite IMMEDIATE transaction (via single-connection serialization + Tx).
func (d *DB) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
