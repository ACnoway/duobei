package gateway

import (
	"context"
	"errors"
	"testing"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

func TestOfferRequiresAuthenticatedNodeAndEpoch(t *testing.T) {
	g := New(nil, "")
	owner := &liveConn{nodeID: "owner", generation: 1}
	other := &liveConn{nodeID: "other", generation: 1}
	g.conns[owner.nodeID], g.conns[other.nodeID] = owner, other
	po := &pendingOffer{nodeID: owner.nodeID, epoch: 3, ch: make(chan protocol.Envelope, 1)}
	g.pendingOffers["a"] = po
	for _, kind := range []string{protocol.TypeTaskAccept, protocol.TypeTaskReject} {
		env := protocol.Envelope{Type: kind, AttemptID: "a", Epoch: 3}
		g.handleMessage(t.Context(), other, env)
		env.NodeID = owner.nodeID
		g.handleMessage(t.Context(), other, env)
		env.Epoch = 2
		g.handleMessage(t.Context(), owner, env)
		if len(po.ch) != 0 {
			t.Fatalf("%s: wrong connection or epoch notified waiter", kind)
		}
		env.Epoch = 3
		g.handleMessage(t.Context(), owner, env)
		if len(po.ch) != 1 || (<-po.ch).Type != kind {
			t.Fatalf("%s: valid reply did not reach waiter", kind)
		}
	}
}

func taskGateway(t *testing.T) (*Gateway, *liveConn) {
	t.Helper()
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.SQL.Exec(`
		INSERT INTO users(id,login,password_hash) VALUES('u','admin','h');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES
			('owner','u','A',X'01','{}'), ('other','u','B',X'02','{}');
		INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e','u','node_local','owner','{}');
		INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('r','e','/r','local:/r','managed');
		INSERT INTO flows(id,owner_id,name) VALUES('f','u','F');
		INSERT INTO flow_versions(flow_id,rev,digest,created_at,author_id) VALUES('f',1,'d',0,'u');
		INSERT INTO flow_steps VALUES('f',1,'s','capture','owner',NULL,'r','{}');
		INSERT INTO flow_runs VALUES('run','f',1,'k','running',0,NULL);
		INSERT INTO step_runs VALUES('sr','run','f',1,'s','running',0,NULL);
		INSERT INTO attempts VALUES('a','sr',1,'owner',3,100,0,'unknown',NULL);
		INSERT INTO repo_holds(repo_id,attempt_id,mode) VALUES('r','a','W');
	`)
	if err != nil {
		t.Fatal(err)
	}
	return New(db, ""), &liveConn{nodeID: "owner", generation: 1}
}

func assertTaskUnchanged(t *testing.T, g *Gateway) {
	t.Helper()
	var intact bool
	err := g.db.SQL.QueryRow(`SELECT state='unknown' AND last_seq=0 AND lease_until=100 AND result_json IS NULL
		AND NOT EXISTS (SELECT 1 FROM events WHERE attempt_id='a')
		AND NOT EXISTS (SELECT 1 FROM attempt_logs WHERE attempt_id='a')
		AND EXISTS (SELECT 1 FROM repo_holds WHERE attempt_id='a' AND repo_id='r' AND mode='W')
		FROM attempts WHERE id='a'`).Scan(&intact)
	if err != nil || !intact {
		t.Fatalf("attempt, events, logs or hold changed: intact=%t err=%v", intact, err)
	}
}

func TestTaskEventsRequireOwnerAndEpoch(t *testing.T) {
	g, owner := taskGateway(t)
	ctx := t.Context()
	g.SetEventBroadcaster(func(kind string, _ any) { t.Fatalf("unexpected broadcast: %s", kind) })
	result := protocol.TaskResultPayload{Outcome: "succeeded"}
	for _, tt := range []struct {
		lc    *liveConn
		epoch int
	}{
		{&liveConn{nodeID: "other", generation: 1}, 3},
		{&liveConn{nodeID: "owner", generation: 2}, 3},
		{owner, 2}, {owner, 0},
	} {
		env := protocol.Envelope{Type: protocol.TypeTaskProgress, AttemptID: "a", Epoch: tt.epoch, Seq: 1, Payload: mustRaw(map[string]string{"message": "progress"})}
		if _, err := g.commitTaskEvent(ctx, tt.lc, env); err == nil {
			t.Fatal("unauthorized progress acknowledged")
		}
		env.Type, env.Payload = protocol.TypeTaskResult, mustRaw(result)
		if _, err := g.commitTaskEvent(ctx, tt.lc, env); err == nil {
			t.Fatal("unauthorized result acknowledged")
		}
		item := protocol.ReconcileItem{AttemptID: "a", Epoch: tt.epoch, State: "running", LastSeq: 1}
		if r := g.reconcileItem(ctx, tt.lc, item); r.Action != "unknown_hold" || r.AckSeq != 0 {
			t.Fatalf("unexpected running resolution: %+v", r)
		}
		item.State, item.Result = "finished", &result
		if r := g.reconcileItem(ctx, tt.lc, item); r.Action != "unknown_hold" || r.AckSeq != 0 {
			t.Fatalf("unexpected finished resolution: %+v", r)
		}
	}
	assertTaskUnchanged(t, g)
}

func TestReconcileOwnedResultAndRetries(t *testing.T) {
	g, owner := taskGateway(t)
	ctx := t.Context()
	var broadcasts int
	g.SetEventBroadcaster(func(string, any) { broadcasts++ })
	item := protocol.ReconcileItem{AttemptID: "a", Epoch: 3, State: "running"}
	if r := g.reconcileItem(ctx, owner, item); r.Action != "continue" {
		t.Fatalf("cannot resume owned attempt: %+v", r)
	}
	env := protocol.Envelope{Type: protocol.TypeTaskProgress, AttemptID: "a", Epoch: 3, Seq: 1, Payload: mustRaw(map[string]string{"message": "started"})}
	for _, wantDup := range []bool{false, true} {
		if dup, err := g.commitTaskEvent(ctx, owner, env); err != nil || dup != wantDup {
			t.Fatalf("progress duplicate=%t, want %t, err=%v", dup, wantDup, err)
		}
	}
	item.State, item.LastSeq, item.Result = "finished", 1, &protocol.TaskResultPayload{Outcome: "succeeded"}
	if r := g.reconcileItem(ctx, owner, item); r.Action != "unknown_hold" {
		t.Fatalf("progress sequence acknowledged as a result: %+v", r)
	}
	item.LastSeq = 2
	for range 2 {
		if r := g.reconcileItem(ctx, owner, item); r.Action != "acked" || r.AckSeq != 2 {
			t.Fatalf("owned result not acknowledged: %+v", r)
		}
	}
	if r := g.reconcileItem(ctx, &liveConn{nodeID: "other", generation: 1}, item); r.Action != "unknown_hold" {
		t.Fatalf("foreign duplicate acknowledged: %+v", r)
	}
	item.LastSeq = 3
	item.Result.Outcome = "failed"
	if r := g.reconcileItem(ctx, owner, item); r.Action != "unknown_hold" {
		t.Fatalf("terminal state overwritten: %+v", r)
	}
	var committed bool
	err := g.db.SQL.QueryRow(`SELECT state='succeeded' AND last_seq=2 AND result_json IS NOT NULL
		AND (SELECT COUNT(*) FROM events WHERE attempt_id='a')=2
		AND (SELECT COUNT(*) FROM attempt_logs WHERE attempt_id='a' AND message='started')=1
		AND NOT EXISTS (SELECT 1 FROM repo_holds WHERE attempt_id='a')
		FROM attempts WHERE id='a'`).Scan(&committed)
	if err != nil || !committed || broadcasts != 2 {
		t.Fatalf("committed=%t, broadcasts=%d, err=%v", committed, broadcasts, err)
	}
}

func TestResultFailuresRetainHoldAndSuppressAck(t *testing.T) {
	g, owner := taskGateway(t)
	g.SetEventBroadcaster(func(kind string, _ any) { t.Fatalf("unexpected broadcast: %s", kind) })
	item := protocol.ReconcileItem{AttemptID: "a", Epoch: 3, State: "finished", LastSeq: 1, Result: &protocol.TaskResultPayload{Outcome: "failed"}}
	if _, err := g.db.SQL.Exec(`CREATE TRIGGER keep_hold BEFORE DELETE ON repo_holds BEGIN SELECT RAISE(ABORT, 'busy'); END;`); err != nil {
		t.Fatal(err)
	}
	if r := g.reconcileItem(t.Context(), owner, item); r.Action != "unknown_hold" {
		t.Fatalf("failed transaction acknowledged: %+v", r)
	}
	assertTaskUnchanged(t, g)
	var calls int
	g.SetResultCallback(func(context.Context, string, string, int, protocol.TaskResultPayload) error {
		calls++
		return errors.New("cannot commit")
	})
	for _, lc := range []*liveConn{{nodeID: "other", generation: 1}, owner} {
		if r := g.reconcileItem(t.Context(), lc, item); r.Action != "unknown_hold" {
			t.Fatalf("invalid callback result acknowledged: %+v", r)
		}
	}
	if calls != 1 {
		t.Fatalf("callback invoked %d times, want owner only", calls)
	}
	assertTaskUnchanged(t, g)
}
