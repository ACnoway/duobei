package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/ACnoway/duobei/internal/store"
)

var ErrRestoreBusy = errors.New("repository busy: cannot start restore")

// RestoreRead identifies an authorized replica and the operation's destination.
// For streaming and browsing, TargetDir is empty. For direct Restic snapshots
// not yet indexed locally, a repository-wide guard still protects the read.
type RestoreRead struct {
	OwnerID, RepoID, ReplicaID, Format, Locator, TargetDir string
}

// Register the read before touching repository data. The restore_jobs triggers
// arbitrate with maintenance and writers, including on other DB connections.
func (read RestoreRead) register(ctx context.Context, tx *sql.Tx, id string) error {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO restore_jobs(id,batch_id,replica_id,repo_id,format,target_dir,state,created_at)
		SELECT ?, p.batch_id, p.id, r.id, ?, ?, 'running', ?
		FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id
		LEFT JOIN replicas p ON p.repo_id=r.id AND p.id=? AND p.format=? AND p.locator=?
		WHERE r.id=? AND e.owner_id=? AND r.detached_at IS NULL
		AND (?='' OR (p.id IS NOT NULL AND p.state<>'forgotten'))
	`, id, read.Format, read.TargetDir, store.NowMillis(), read.ReplicaID, read.Format, read.Locator,
		read.RepoID, read.OwnerID, read.ReplicaID)
	if err != nil {
		if store.IsRepoHoldConflict(err) {
			return ErrRestoreBusy
		}
		return err
	}
	return requireRestoreRow(res, nil)
}

func requireRestoreRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return store.ErrNotFound
	}
	return nil
}

// BeginRestoreRead acquires the durable guard for synchronous API reads.
func (r *Runner) BeginRestoreRead(ctx context.Context, read RestoreRead) (string, error) {
	if read.ReplicaID == "" {
		return "", store.ErrNotFound
	}
	id := store.NewID("rsj")
	err := r.db.WithTx(ctx, func(tx *sql.Tx) error { return read.register(ctx, tx, id) })
	if err != nil {
		return "", err
	}
	return id, nil
}

func (r *Runner) FinishRestoreRead(id string, succeeded bool, estimatedBytes int64) error {
	return r.finishRestore(id, succeeded, estimatedBytes, nil)
}

// Finalization must survive request cancellation. If either update fails, roll
// back both and keep maintenance blocked for manual reconciliation.
func (r *Runner) finishRestore(id string, succeeded bool, estimatedBytes int64, job *store.Job) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	state := "failed"
	if succeeded {
		state = "succeeded"
	}
	now := store.NowMillis()
	err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
		if job != nil {
			if err := requireRestoreRow(tx.ExecContext(ctx, `
				UPDATE jobs SET state=?, result_json=NULLIF(?,''), error_json=NULLIF(?,''), updated_at=?
				WHERE id=? AND kind='restore' AND state='running'
			`, state, string(job.ResultJSON), string(job.ErrorJSON), now, id)); err != nil {
				return err
			}
		}
		return requireRestoreRow(tx.ExecContext(ctx, `
			UPDATE restore_jobs SET state=?, finished_at=?, estimated_bytes=? WHERE id=? AND state='running'
		`, state, now, estimatedBytes, id))
	})
	if err != nil {
		log.Printf("[duobei] restore %s: failed to persist terminal state; check hold before maintenance: %v", id, err)
		return fmt.Errorf("finalize restore %s: %w", id, err)
	}
	return nil
}
