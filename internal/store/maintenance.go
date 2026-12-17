package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// IsRepoHoldConflict also recognizes the guard triggers for callers that
// insert restore jobs or repo holds directly. Other DB failures are not busy.
func IsRepoHoldConflict(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.Is(err, ErrConflict) || (errors.As(err, &sqliteErr) &&
		sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_TRIGGER &&
		strings.Contains(sqliteErr.Error(), "repository hold conflict"))
}

// AcquireMaintenanceTx claims the repository in the same transaction as the
// plan transition. Commit the claim before starting any external operation.
func AcquireMaintenanceTx(ctx context.Context, tx *sql.Tx, repoID, holderID string) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO maintenance_holds(repo_id, holder_id, created_at) VALUES(?,?,?)`, repoID, holderID, NowMillis())
	return checkMaintenanceChange(res, err)
}

// ReleaseMaintenance cannot release a newer claim owned by a different run.
func ReleaseMaintenance(ctx context.Context, db *DB, repoID, holderID string) error {
	res, err := db.SQL.ExecContext(ctx, `DELETE FROM maintenance_holds WHERE repo_id=? AND holder_id=?`, repoID, holderID)
	return checkMaintenanceChange(res, err)
}

func checkMaintenanceChange(res sql.Result, err error) error {
	if IsRepoHoldConflict(err) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
