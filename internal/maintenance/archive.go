package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/store"
)

type archiveRemoval struct {
	item                    replica
	repoID, repoPath, setID string
	files                   []string
}

func validComponent(s string) bool {
	return s != "." && filepath.IsLocal(s) && filepath.Base(s) == s && !strings.ContainsAny(s, `\:`)
}

// The replica locator is never authority for a recursive deletion. Resolve one
// exact set from the recorded batch and repository and enumerate its parts.
func prepareArchiveRemoval(ctx context.Context, db *store.DB, repoID, repoPath string, it replica) (archiveRemoval, error) {
	ar := archiveRemoval{item: it, repoID: repoID, repoPath: repoPath}
	if !validComponent(it.BatchID) || !validComponent(filepath.Base(it.SnapshotID)) {
		return ar, errors.New("invalid archive set identity")
	}
	ar.setID = filepath.Base(it.SnapshotID)
	dir := filepath.Join(repoPath, "archives", it.BatchID, ar.setID)
	if it.SnapshotID != dir {
		return ar, errors.New("archive locator outside its batch directory")
	}
	var count int
	err := db.SQL.QueryRowContext(ctx, `SELECT part_count FROM archive_sets WHERE id=? AND repo_id=? AND batch_id=? AND format=? AND manifest_path=? AND sig_path=? AND state<>'forgotten'`, ar.setID, repoID, it.BatchID, it.format, filepath.Join(dir, "manifest.json"), filepath.Join(dir, "manifest.sig")).Scan(&count)
	if err != nil {
		return ar, fmt.Errorf("resolve archive set: %w", err)
	}
	rows, err := db.SQL.QueryContext(ctx, `SELECT ordinal,name,remote_path FROM archive_parts WHERE set_id=? ORDER BY ordinal`, ar.setID)
	if err != nil {
		return ar, err
	}
	defer rows.Close()
	for rows.Next() {
		var ordinal int
		var name, path string
		if err := rows.Scan(&ordinal, &name, &path); err != nil {
			return ar, err
		}
		if ordinal != len(ar.files)+1 || name != fmt.Sprintf("part-%06d", ordinal) || path != filepath.Join(dir, name) {
			return ar, errors.New("archive part metadata mismatch")
		}
		ar.files = append(ar.files, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return ar, err
	}
	if count <= 0 || count != len(ar.files) {
		return ar, errors.New("archive part count mismatch")
	}
	ar.files = append(ar.files, "manifest.sig", "manifest.json")
	return ar, ar.checkFiles(false)
}

func (ar archiveRemoval) checkFiles(remove bool) error {
	root, err := os.OpenRoot(ar.repoPath)
	if err != nil {
		return err
	}
	defer root.Close()
	dir := ""
	for _, part := range []string{"archives", ar.item.BatchID, ar.setID} {
		dir = filepath.Join(dir, part)
		info, err := root.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("invalid archive directory or symlink")
		}
	}
	set, err := root.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer set.Close()
	f, err := set.Open(".")
	if err != nil {
		return err
	}
	entries, readErr := f.ReadDir(-1)
	if err := errors.Join(readErr, f.Close()); err != nil {
		return err
	}
	if len(entries) != len(ar.files) {
		return errors.New("unexpected archive directory contents")
	}
	for _, name := range ar.files {
		info, err := set.Lstat(name)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("archive contains symlink or non-file entry")
		}
	}
	if !remove {
		return nil
	}
	for _, name := range ar.files {
		if err := set.Remove(name); err != nil {
			return err
		}
	}
	return root.Remove(dir)
}

func (ar archiveRemoval) remove(ctx context.Context, db *store.DB) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	// Check exact row updates before touching the filesystem. A failure leaves
	// the transaction uncommitted and never removes unregistered files.
	return db.WithTx(finish, func(tx *sql.Tx) error {
		if err := markForgotten(finish, tx, ar.repoID, ar.item.ForgetCandidate, ar.item.format); err != nil {
			return err
		}
		if err := oneRow(tx.ExecContext(finish, `UPDATE archive_sets SET state='forgotten' WHERE id=? AND repo_id=? AND batch_id=? AND format=? AND manifest_path=? AND sig_path=? AND state<>'forgotten'`, ar.setID, ar.repoID, ar.item.BatchID, ar.item.format, filepath.Join(ar.item.SnapshotID, "manifest.json"), filepath.Join(ar.item.SnapshotID, "manifest.sig"))); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return ar.checkFiles(true)
	})
}
