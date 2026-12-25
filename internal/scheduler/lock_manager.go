package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrNodeSlotExhausted = errors.New("node concurrency limit reached")
	ErrWriterWaiting     = errors.New("writer is waiting on physical repository")
)

// LockManager coordinates ordered multi-repository physical locks, writer priority, and node slot quotas.
type LockManager struct {
	mu             sync.Mutex
	waitingWriters map[string]int // physicalKey -> count of queued writers
}

func NewLockManager() *LockManager {
	return &LockManager{
		waitingWriters: make(map[string]int),
	}
}

// MarkWriterWaiting increments the queued writer count for a physical repository so new readers yield.
func (lm *LockManager) MarkWriterWaiting(physicalKey string) {
	lm.mu.Lock()
	lm.waitingWriters[physicalKey]++
	lm.mu.Unlock()
}

// ClearWriterWaiting decrements the queued writer count for a physical repository.
func (lm *LockManager) ClearWriterWaiting(physicalKey string) {
	lm.mu.Lock()
	if lm.waitingWriters[physicalKey] > 1 {
		lm.waitingWriters[physicalKey]--
	} else {
		delete(lm.waitingWriters, physicalKey)
	}
	lm.mu.Unlock()
}

func (lm *LockManager) hasWaitingWriter(physicalKey string) bool {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.waitingWriters[physicalKey] > 0
}

type lockTarget struct {
	repoID      string
	physicalKey string
	mode        string // "R" or "W"
}

// AcquireOrderedTx acquires all repository locks in deterministic sorted physical_key order,
// enforces reader/writer exclusion across aliases sharing the same physical_key,
// applies writer priority, and verifies node concurrency slot limits inside one SQLite transaction.
func (lm *LockManager) AcquireOrderedTx(ctx context.Context, tx *sql.Tx, attemptID, nodeID string, repoModes map[string]string) error {
	// 1. Check node concurrency slots (including unknown attempts from disconnected nodes).
	var maxConc, activeCount int
	if err := tx.QueryRowContext(ctx, `SELECT max_concurrency FROM nodes WHERE id=?`, nodeID).Scan(&maxConc); err != nil {
		return fmt.Errorf("read node concurrency: %w", err)
	}
	if maxConc <= 0 {
		maxConc = 2
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT CASE WHEN EXISTS(SELECT 1 FROM remote_captures WHERE node_id=?1 AND finished_at IS NULL)
 THEN ?3 ELSE count(*) END FROM attempts
 WHERE node_id=?1 AND id<>?2 AND state IN ('offered','running','cancel_pending','unknown')
	`, nodeID, attemptID, maxConc).Scan(&activeCount); err != nil {
		return err
	}
	if activeCount >= maxConc {
		return fmt.Errorf("%w: node %s (%d/%d)", ErrNodeSlotExhausted, nodeID, activeCount, maxConc)
	}

	// 2. Resolve physical_keys and sort deterministically to prevent deadlocks.
	targets := make([]lockTarget, 0, len(repoModes))
	for repoID, mode := range repoModes {
		if mode != "R" && mode != "W" {
			return fmt.Errorf("invalid lock mode %q", mode)
		}
		var physKey string
		if err := tx.QueryRowContext(ctx, `SELECT physical_key FROM repositories WHERE id=?`, repoID).Scan(&physKey); err != nil {
			return fmt.Errorf("resolve physical_key for %s: %w", repoID, err)
		}
		targets = append(targets, lockTarget{repoID: repoID, physicalKey: physKey, mode: mode})
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].physicalKey != targets[j].physicalKey {
			return targets[i].physicalKey < targets[j].physicalKey
		}
		return targets[i].repoID < targets[j].repoID
	})

	// 3. Check conflicts across ALL repositories sharing the same physical_key (preventing alias bypass).
	for _, tgt := range targets {
		if tgt.mode == "R" && lm.hasWaitingWriter(tgt.physicalKey) {
			return fmt.Errorf("%w: %s", ErrWriterWaiting, tgt.physicalKey)
		}

		var conflictCount int
		if tgt.mode == "W" {
			err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM repo_holds h
				JOIN repositories r ON r.id = h.repo_id
				WHERE r.physical_key = ?
			`, tgt.physicalKey).Scan(&conflictCount)
			if err != nil {
				return err
			}
		} else {
			err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM repo_holds h
				JOIN repositories r ON r.id = h.repo_id
				WHERE r.physical_key = ? AND h.mode = 'W'
			`, tgt.physicalKey).Scan(&conflictCount)
			if err != nil {
				return err
			}
		}
		if conflictCount > 0 {
			return fmt.Errorf("%w: physical repository %s is held", store.ErrConflict, tgt.physicalKey)
		}

		res, err := tx.ExecContext(ctx, `INSERT INTO repo_holds(repo_id, attempt_id, mode) VALUES(?,?,?)`, tgt.repoID, attemptID, tgt.mode)
		if err != nil {
			if store.IsRepoHoldConflict(err) {
				return store.ErrConflict
			}
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.New("repository hold not acquired")
		}
	}
	return nil
}
