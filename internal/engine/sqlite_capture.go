package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/ACnoway/duobei/internal/agent"
)

// ExportSQLiteOnline creates a consistent standalone snapshot of srcDBPath at destDBPath
// using SQLite's online VACUUM INTO mechanism, then verifies PRAGMA integrity_check.
func ExportSQLiteOnline(ctx context.Context, srcDBPath, destDBPath string) error {
	info, err := os.Stat(srcDBPath)
	if err != nil {
		return fmt.Errorf("stat sqlite db %s: %w", srcDBPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory, expected sqlite database file", srcDBPath)
	}
	if err := os.MkdirAll(filepath.Dir(destDBPath), 0o750); err != nil {
		return err
	}
	_ = os.Remove(destDBPath)

	dsn := srcDBPath + "?_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open source sqlite %s: %w", srcDBPath, err)
	}
	defer db.Close()

	escaped := strings.ReplaceAll(destDBPath, "'", "''")
	if _, err := db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped)); err != nil {
		return fmt.Errorf("online sqlite backup (%s): %w", srcDBPath, err)
	}

	// Verify integrity of exported snapshot copy.
	verifyDB, err := sql.Open("sqlite", destDBPath+"?mode=ro")
	if err != nil {
		return fmt.Errorf("open exported sqlite for verification: %w", err)
	}
	defer verifyDB.Close()

	var result string
	if err := verifyDB.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("sqlite integrity_check query failed: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(result), "ok") {
		return fmt.Errorf("sqlite integrity_check failed: %s", result)
	}
	return nil
}

// StageSQLiteDatabases exports each SQLite database safely into stageRoot while preserving
// its relative path under its matching source root, and returns exclude patterns for live
// database files (+ -wal, -shm, -journal).
func StageSQLiteDatabases(ctx context.Context, sqlitePaths, sourceRoots []string, stageRoot string) ([]string, []string, error) {
	exported := make([]string, 0, len(sqlitePaths))
	excludes := make([]string, 0, len(sqlitePaths)*4)

	canonRoots := make([]string, 0, len(sourceRoots))
	for _, r := range sourceRoots {
		if cr, err := agent.CanonicalPath(r); err == nil {
			canonRoots = append(canonRoots, cr)
		}
	}

	for _, dbPath := range sqlitePaths {
		dbPath = strings.TrimSpace(dbPath)
		if dbPath == "" {
			continue
		}
		canonDB, err := agent.CanonicalPath(dbPath)
		if err != nil {
			return nil, nil, err
		}
		relPath := filepath.Base(canonDB)
		for _, cr := range canonRoots {
			if agent.IsWithin(canonDB, cr) {
				if r, err := filepath.Rel(cr, canonDB); err == nil {
					relPath = r
					break
				}
			}
		}

		destPath := filepath.Join(stageRoot, relPath)
		if err := ExportSQLiteOnline(ctx, canonDB, destPath); err != nil {
			return nil, nil, err
		}
		exported = append(exported, destPath)

		// Exclude active DB and its WAL/SHM/journal sidecar files from raw source scanning.
		excludes = append(excludes,
			canonDB,
			canonDB+"-wal",
			canonDB+"-shm",
			canonDB+"-journal",
		)
	}

	if len(exported) == 0 && len(sqlitePaths) > 0 {
		return nil, nil, errors.New("no valid sqlite paths exported")
	}
	return exported, excludes, nil
}
