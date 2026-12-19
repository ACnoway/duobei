package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestReplicationLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell Restic stand-in")
	}
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(root, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.SQL.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	want := func(query string, expected int) {
		t.Helper()
		var got int
		if err := db.SQL.QueryRowContext(ctx, query).Scan(&got); err != nil || got != expected {
			t.Fatalf("%s: got %d, want %d: %v", query, got, expected, err)
		}
	}
	v := vault.New(db, filepath.Join(root, "master.key"))
	if err := v.InitAuto(ctx); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO users(id,login,password_hash) VALUES('u','user','hash'),('other','bob','hash');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,is_local,max_concurrency) VALUES('n','u','node',X'01','{}',1,1);
		INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e','u','node_local','n','{}');`)
	secret, err := v.CreateCredential(ctx, "u", "test", "restic_password", []byte("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"src", "dst"} {
		path := filepath.Join(root, id)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "config"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin,secret_ref,can_write) VALUES(?,'e',?,?,'managed',?,1)`, id, path, id, secret.ID)
	}
	exec(`INSERT INTO flows(id,owner_id,name) VALUES('f','u','flow');
		INSERT INTO flow_versions(flow_id,rev,digest,created_at,author_id) VALUES('f',1,'digest',0,'u');
		INSERT INTO flow_steps VALUES('f',1,'copy','replicate','n','src','dst','{}');
		INSERT INTO batches(id,captured_at,complete,provenance) VALUES('batch',1,1,'duobei'),('other',2,1,'duobei');
		INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES
		('a','batch','src','restic','11111111','forgotten'),('b','batch','src','restic','aaaaaaaa','verified_upload');`)
	tool := filepath.Join(root, "restic")
	stub := func(body string) {
		t.Helper()
		if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRunner(db, v, &engine.ResticEngine{Binary: tool}, agent.Config{AllowedRepos: []string{root}, WorkDir: filepath.Join(root, "work")})
	manual := ReplicationSpec{BatchID: "batch", SourceRepoID: "src", TargetRepoID: "dst"}
	bound := manual
	bound.FlowID, bound.FlowRev, bound.StepID = "f", 1, "copy"
	bound.VerifyRead = true
	noHolds := func() {
		t.Helper()
		want(`SELECT count(*) FROM repo_holds`, 0)
		want(`SELECT count(*) FROM maintenance_holds`, 0)
		want(`SELECT count(*) FROM attempts WHERE state='running'`, 0)
	}
	exec(`INSERT INTO maintenance_holds VALUES('dst','other',1)`)
	for _, spec := range []ReplicationSpec{manual, bound} {
		for _, mode := range []string{"online", "archive"} {
			spec.Mode = mode
			if _, err := r.ReplicateBatch(ctx, "u", spec); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("%s maintenance did not block copy: %v", mode, err)
			}
		}
	}
	want(`SELECT count(*) FROM maintenance_holds WHERE holder_id='other'`, 1)
	exec(`DELETE FROM maintenance_holds WHERE holder_id='other'`)
	noHolds()
	for _, change := range []struct{ set, undo string }{
		{`UPDATE credentials SET owner_id='other'`, `UPDATE credentials SET owner_id='u'`},
		{`UPDATE flows SET owner_id='other'`, `UPDATE flows SET owner_id='u'`},
		{`UPDATE endpoints SET owner_id='other'`, `UPDATE endpoints SET owner_id='u'`},
		{`UPDATE batches SET complete=0`, `UPDATE batches SET complete=1`},
		{`UPDATE nodes SET revoked_at=1`, `UPDATE nodes SET revoked_at=NULL`},
		{`UPDATE flow_steps SET op='verify'`, `UPDATE flow_steps SET op='replicate'`},
		{`UPDATE replicas SET state='incomplete' WHERE id='b'`, `UPDATE replicas SET state='verified_upload' WHERE id='b'`},
	} {
		exec(change.set)
		if _, err := r.ReplicateBatch(ctx, "u", bound); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: unexpected error %v", change.set, err)
		}
		exec(change.undo)
	}
	exec(`CREATE TRIGGER skip_lock BEFORE INSERT ON repo_holds WHEN NEW.mode='W' BEGIN SELECT RAISE(IGNORE); END`)
	if _, err := r.ReplicateBatch(ctx, "u", bound); err == nil || !strings.Contains(err.Error(), "hold not acquired") {
		t.Fatalf("missing lock was ignored: %v", err)
	}
	exec(`DROP TRIGGER skip_lock`)
	noHolds()
	want(`SELECT count(*) FROM flow_runs`, 0)
	stub(`exit 1`)
	if _, err := r.ReplicateBatch(ctx, "u", manual); err == nil {
		t.Fatal("ignored manual copy error")
	}
	noHolds()
	failures := 0
	failed := func(err error, text string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Fatalf("expected failure containing %q, got %v", text, err)
		}
		failures++
		noHolds()
		want(`SELECT count(*) FROM attempts a JOIN step_runs s ON s.id=a.step_run_id
			JOIN flow_runs f ON f.id=s.run_id JOIN step_inputs i ON i.step_run_id=s.id
			WHERE a.state='failed' AND s.state='failed' AND f.state='failed' AND f.finished_at IS NOT NULL
			AND i.batch_id='batch' AND i.replica_id='b'`, failures)
		want(`SELECT count(*) FROM deliveries`, 0)
		want(`SELECT count(*) FROM checks`, 0)
		want(`SELECT count(*) FROM replicas WHERE repo_id='dst' AND batch_id='batch'`, 0)
	}
	_, err = r.ReplicateBatch(ctx, "u", bound)
	failed(err, "")
	// Cancel only once the child has started, so the claim is already committed.
	stub(`: > "$0.started"; exec sleep 30`)
	request, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.ReplicateBatch(request, "u", bound)
		done <- err
	}()
	for {
		if _, err := os.Stat(tool + ".started"); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("tool exited before cancellation: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	want(`SELECT count(*) FROM repo_holds WHERE (repo_id='src' AND mode='R') OR (repo_id='dst' AND mode='W')`, 2)
	if _, err := r.ReplicateBatch(ctx, "u", bound); !errors.Is(err, ErrNodeSlotExhausted) {
		t.Fatalf("second request did not observe the slot limit: %v", err)
	}
	cancel()
	failed(<-done, "")
	const list = `case " $* " in *" snapshots "*) echo '[{"id":"bbbbbbbb","original":"aaaaaaaa"}]'; exit 0;; esac`
	stub(list + "\nexit 1")
	_, err = r.ReplicateBatch(ctx, "u", bound)
	failed(err, "readback")
	stub(list + "\nexit 0")
	exec(`INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES('old','other','dst','restic','bbbbbbbb','verified')`)
	_, err = r.ReplicateBatch(ctx, "u", bound)
	failed(err, "conflicts")
	exec(`DELETE FROM replicas WHERE id='old'`)
	for _, trigger := range []string{
		`BEFORE INSERT ON deliveries BEGIN SELECT RAISE(ABORT,'injected'); END`,
		`BEFORE UPDATE ON step_runs WHEN NEW.state='succeeded' BEGIN SELECT RAISE(IGNORE); END`,
	} {
		exec("CREATE TRIGGER fail_result " + trigger)
		_, err = r.ReplicateBatch(ctx, "u", bound)
		failed(err, "")
		exec(`DROP TRIGGER fail_result`)
	}
	first, err := r.ReplicateBatch(ctx, "u", bound)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.ReplicateBatch(ctx, "u", bound)
	if err != nil || second.ReplicaID != first.ReplicaID {
		t.Fatalf("retry: %+v %v", second, err)
	}
	noHolds()
	want(`SELECT count(*) FROM deliveries WHERE state='verified'`, 1)
	want(`SELECT count(*) FROM checks WHERE kind='restic_check_read_data'`, 2)
	want(`SELECT count(*) FROM flow_runs WHERE state='success' AND finished_at IS NOT NULL`, 2)

	// When even the failure transaction cannot commit, keep both locks and
	// the original running states together for reconciliation.
	exec(`CREATE TRIGGER fail_finish BEFORE UPDATE ON flow_runs BEGIN SELECT RAISE(ABORT,'finish failed'); END`)
	stub(`exit 1`)
	if _, err := r.ReplicateBatch(ctx, "u", bound); err == nil || !strings.Contains(err.Error(), "finalize replication") {
		t.Fatalf("lost finalization failure: %v", err)
	}
	want(`SELECT count(*) FROM repo_holds h JOIN attempts a ON a.id=h.attempt_id
		JOIN step_runs s ON s.id=a.step_run_id JOIN flow_runs f ON f.id=s.run_id
		WHERE a.state='running' AND s.state='running' AND f.state='running'`, 2)
	want(`SELECT count(*) FROM deliveries WHERE state='verified'`, 1)
}
