package gateway

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

func captureGateway(t *testing.T) (*Gateway, *liveConn) {
	t.Helper()
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	g := New(db, "")
	_, err = db.SQL.Exec(`INSERT INTO users(id,login,password_hash) VALUES('u','u','h'),('x','x','h');
 INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES ('n','u','A',X'01','{}'),('b','x','B',X'02','{}');
 INSERT INTO enrollments(id,owner_id,token_hash,expires_at,used_at,node_id,created_at) VALUES ('e','u','t',10,1,'n',0);
 INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('ep','u','node_local','n','{}');`)
	if err != nil {
		t.Fatal(err)
	}
	p := protocol.CaptureProfile{Source: "/source", Repo: "/backup", NativeID: strings.Repeat("a", 64)}
	lc := &liveConn{nodeID: "n", generation: 1, connID: "c", closed: make(chan struct{})}
	if err := g.activate(t.Context(), lc, "", mustRaw(map[string]any{"capture": p})); err != nil {
		t.Fatal(err)
	}
	return g, lc
}

func TestProfileAuthorizationDrift(t *testing.T) {
	g, lc := captureGateway(t)
	ctx := t.Context()
	check := func(owner string, want bool) {
		t.Helper()
		err := g.db.WithTx(ctx, func(tx *sql.Tx) error { return authorizeCapture(ctx, tx, lc, owner, *lc.capture) })
		if (err == nil) != want {
			t.Fatalf("authorized=%v, want %v: %v", err == nil, want, err)
		}
	}
	check("u", true)
	check("x", false)
	for _, change := range []string{
		`UPDATE nodes SET generation=2`, `UPDATE nodes SET revoked_at=2`, `UPDATE nodes SET max_concurrency=0`,
		`UPDATE nodes SET capabilities_json='{}'`, `UPDATE nodes SET owner_id='x'`, `UPDATE nodes SET is_local=1`,
		`UPDATE enrollments SET allowed_roles_json='["runner","storage"]'`, `UPDATE system_state SET paused=1`,
		`UPDATE device_sessions SET disconnected_at=10`,
		`INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin,native_id) VALUES('r','ep','/other','other','managed','` + lc.capture.NativeID + `')`,
	} {
		tx, err := g.db.SQL.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(change); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		err = authorizeCapture(ctx, tx, lc, "u", *lc.capture)
		tx.Rollback()
		if err == nil {
			t.Errorf("accepted after %s", change)
		}
	}
	check("u", true)
}

const reserveProfile = `INSERT INTO remote_captures(id,owner_id,node_id,generation,connection_id,request_key,source,repo,native_id,state,created_at) VALUES(?, 'u', ?,1,'c',?,'/source','/backup',?,?,1)`

func TestProfileReceiptAndRecovery(t *testing.T) {
	g, lc := captureGateway(t)
	ctx := t.Context()
	db := g.db.SQL
	insert := func(id, node, state string) error {
		_, err := db.Exec(reserveProfile, id, node, id, lc.capture.NativeID, state)
		return err
	}
	if err := insert("rc_first", "n", "offered"); err != nil {
		t.Fatal(err)
	}
	result := protocol.TaskResultPayload{Outcome: "succeeded", Complete: true, SnapshotID: strings.Repeat("c", 64)}
	item := protocol.ReconcileItem{AttemptID: "rc_first", Epoch: 1, LastSeq: 1, State: "finished", Result: &result}
	hold := func(c *liveConn, i protocol.ReconcileItem) {
		t.Helper()
		if r := g.reconcileItem(ctx, c, i); r.Action != "unknown_hold" {
			t.Fatalf("invalid receipt accepted: %+v", r)
		}
	}
	hold(lc, item) // acceptance is not permission to claim a result
	if err := g.RecoverSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := insert("rc_run", "n", "running"); err != nil {
		t.Fatal(err)
	}
	if err := g.RecoverSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := insert("rc_second", "b", "offered"); err == nil {
		t.Fatal("unknown reservation released across restart")
	}
	if _, err := db.Exec(`INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin,native_id) VALUES('r','ep','/other','other','managed',?)`, lc.capture.NativeID); err == nil {
		t.Fatal("registered a busy repository alias")
	}
	items, err := g.RecentCaptures(ctx, "u", "n")
	if err != nil || len(items) != 2 || items[0].State != "unknown" || items[1].State != "failed" {
		t.Fatalf("restart states: %+v, %v", items, err)
	}
	if other, err := g.RecentCaptures(ctx, "x", "n"); err != nil || len(other) != 0 {
		t.Fatal("foreign history")
	}
	item.AttemptID = "rc_run"
	hold(lc, item)
	current := &liveConn{nodeID: "n", generation: 1, connID: "new", closed: make(chan struct{})}
	// The previous process died. Reconnect without a capture profile to deliver its finished journal.
	delete(g.conns, "n")
	if err := g.activate(ctx, current, "", nil); err != nil {
		t.Fatal(err)
	}
	g.disconnect(lc) // a delayed old socket must not affect the new one
	for _, bad := range []*liveConn{lc, {nodeID: "b", generation: 1, connID: "new"}, {nodeID: "n", generation: 2, connID: "new"}} {
		hold(bad, item)
	}
	for _, mutate := range []func(*protocol.ReconcileItem){
		func(i *protocol.ReconcileItem) { i.Epoch++ }, func(i *protocol.ReconcileItem) { i.LastSeq = 0 }, func(i *protocol.ReconcileItem) { i.LastSeq = 99 },
		func(i *protocol.ReconcileItem) { i.Result.Complete = false }, func(i *protocol.ReconcileItem) { i.Result.SnapshotID = "short" }, func(i *protocol.ReconcileItem) { i.Result.SafeMessage = "secret" }, func(i *protocol.ReconcileItem) { i.Result.Data = json.RawMessage(`"secret"`) },
	} {
		bad, copy := item, result
		bad.Result = &copy
		mutate(&bad)
		hold(current, bad)
	}
	if _, err = db.Exec(`CREATE TRIGGER reject_receipt BEFORE UPDATE ON remote_captures BEGIN SELECT RAISE(ABORT,'injected'); END;`); err != nil {
		t.Fatal(err)
	}
	hold(current, item)
	if _, err = db.Exec(`DROP TRIGGER reject_receipt`); err != nil {
		t.Fatal(err)
	}
	env := protocol.Envelope{Type: protocol.TypeTaskResult, AttemptID: item.AttemptID, Epoch: 1, Seq: 1, Payload: mustRaw(result)}
	if dup, err := g.commitTaskEvent(ctx, current, env); err != nil || dup {
		t.Fatalf("receipt: %v %v", dup, err)
	}
	if r := g.reconcileItem(ctx, current, item); r.Action != "acked" || r.AckSeq != 1 {
		t.Fatalf("lost ACK: %+v", r)
	}
	result.SnapshotID = strings.Repeat("b", 64)
	hold(current, item)
	if err := insert("rc_next", "n", "running"); err != nil {
		t.Fatal(err)
	}
	item.AttemptID = "rc_next"
	item.Result = &protocol.TaskResultPayload{Outcome: "unknown", ExitCode: -1}
	if r := g.reconcileItem(ctx, current, item); r.Action != "acked" {
		t.Fatalf("uncertain report not recorded: %+v", r)
	}
	if err := insert("rc_more", "n", "running"); err == nil {
		t.Fatal("uncertain write dropped reservation")
	}
	g.disconnect(current)
	if err := g.RevokeNode(ctx, "u", "n", "req"); err != nil {
		t.Fatal(err)
	}
	hold(current, item)
}
