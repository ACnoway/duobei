package scheduler_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
)

func TestPhysicalRepoLockingWriterPriorityAndNodeQuota(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	// Seed user, node (max_concurrency=2), endpoint, repo, flow, step, run, step_runs, attempts
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO users(id,login,password_hash) VALUES('u1','admin','h')`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,max_concurrency) VALUES('n1','u1','B',X'01','{}',2)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e1','u1','node_local','n1','{}')`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('r1','e1','/pool/r1','local:/pool/r1','managed')`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO flows(id,owner_id,name) VALUES('f1','u1','F')`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO flow_versions(flow_id,rev,digest,created_at,author_id) VALUES('f1',1,'d',0,'u1')`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO flow_steps VALUES('f1',1,'s1','capture','n1',NULL,'r1','{}')`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO flow_runs VALUES('run1','f1',1,'k1','running',0,NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO step_runs VALUES('sr1','run1','f1',1,'s1','running',0,NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO flow_runs VALUES('run2','f1',1,'k2','running',0,NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO step_runs VALUES('sr2','run2','f1',1,'s1','running',0,NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO flow_runs VALUES('run3','f1',1,'k3','running',0,NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO step_runs VALUES('sr3','run3','f1',1,'s1','running',0,NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO attempts VALUES('a1','sr1',1,'n1',1,999999,0,'running',NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO attempts VALUES('a2','sr2',1,'n1',1,999999,0,'running',NULL)`)
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO attempts VALUES('a3','sr3',1,'n1',1,999999,0,'queued',NULL)`)

	lm := scheduler.NewLockManager()

	// Two shared readers succeed concurrently
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return lm.AcquireOrderedTx(ctx, tx, "a1", "n1", map[string]string{"r1": "R"})
	}); err != nil {
		t.Fatalf("first reader failed: %v", err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return lm.AcquireOrderedTx(ctx, tx, "a2", "n1", map[string]string{"r1": "R"})
	}); err != nil {
		t.Fatalf("second concurrent reader failed: %v", err)
	}

	// Third attempt hits node concurrency limit (2/2 running)
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		return lm.AcquireOrderedTx(ctx, tx, "a3", "n1", map[string]string{"r1": "R"})
	})
	if !errors.Is(err, scheduler.ErrNodeSlotExhausted) {
		t.Fatalf("expected ErrNodeSlotExhausted, got %v", err)
	}

	// Mark a2 finished and verify writer priority blocks new readers while writer waits
	_, _ = db.SQL.ExecContext(ctx, `DELETE FROM repo_holds WHERE attempt_id='a2'; UPDATE attempts SET state='succeeded' WHERE id='a2'`)
	lm.MarkWriterWaiting("local:/pool/r1")
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		return lm.AcquireOrderedTx(ctx, tx, "a3", "n1", map[string]string{"r1": "R"})
	})
	if !errors.Is(err, scheduler.ErrWriterWaiting) {
		t.Fatalf("expected ErrWriterWaiting, got %v", err)
	}
	lm.ClearWriterWaiting("local:/pool/r1")

	// Writer must still fail while reader a1 holds R lock
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		return lm.AcquireOrderedTx(ctx, tx, "a3", "n1", map[string]string{"r1": "W"})
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict for writer while reader holds lock, got %v", err)
	}
}
