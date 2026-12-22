package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestResourceOwnership(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v := vault.New(db, filepath.Join(root, "master.key"))
	if err := v.InitAuto(ctx); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db, auth: auth.NewService(db, ""), vault: v}
	s.runner = scheduler.NewRunner(db, v, nil, s.agentCfg)
	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO users(id,login,password_hash) VALUES ('a','alice','-'),('b','bob','-');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,is_local) VALUES
		 ('local','a','local',X'01','{}',1),('remote','a','remote',X'02','{}',0),('other','b','other',X'03','{}',0);
		INSERT INTO endpoints(id,owner_id,kind,config_json) VALUES ('e1','a','local','{}'),('e2','b','local','{}');
		INSERT INTO credentials(id,owner_id,kind,version,key_version,wrapped_key,sealed_value) VALUES ('ca','a','pass',1,1,X'01',X'02'),('cb','b','pass',1,1,X'03',X'04');
		INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin,secret_ref) VALUES
		 ('ra','e1','/a','local:a','managed','ca'),('rb','e2','/b','local:b','managed','cb');
		INSERT INTO batches(id,captured_at,complete,provenance) VALUES ('mine',1,1,'imported'),('theirs',2,1,'imported');
		INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES
		 ('pa','mine','ra','restic','aaaaaaaa','verified'),('pb','theirs','rb','restic','bbbbbbbb','verified'),('mixed','mine','rb','restic','cccccccc','verified');
		INSERT INTO patrol_policies(id,owner_id,repo_id,kind,created_at) VALUES ('foreign','b','rb','structural',1),('legacy','a','rb','structural',1);
		INSERT INTO hooks(id,owner_id,name,node_id,phase,active_rev,created_at) VALUES ('hook','a','remote','remote','pre',1,1);
		INSERT INTO hook_versions(hook_id,rev,digest,key_version,wrapped_key,sealed_body,created_at) VALUES ('hook',1,'digest',1,X'01',X'02',1);
		INSERT INTO relay_routes(id,owner_id,name,source_node_id,target_node_id,target_addr,enabled,quota_bytes,created_at) VALUES
		 ('route','a','route','local','remote','unused',1,100,1),('legacy','a','legacy','local','other','unused',1,100,1)`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.ExecContext(ctx, `INSERT INTO relay_sessions(id,route_id,owner_id,source_node_id,target_node_id,target_addr,token_hash,quota_bytes,expires_at,created_at)
		VALUES ('session','route','a','local','remote','unused',?,100,?,1)`, auth.HashToken("test-token"), store.NowMillis()+60000); err != nil {
		t.Fatal(err)
	}
	call := func(actor string, handler http.HandlerFunc, id, body string, want int) string {
		t.Helper()
		req := httptest.NewRequestWithContext(context.WithValue(ctx, ctxSessionKey{}, &auth.Session{UserID: actor}), "POST", "/", strings.NewReader(body))
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", actor, id, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	if _, err := db.SQL.Exec(`INSERT INTO enrollments(id,owner_id,token_hash,expires_at,created_at) VALUES ('invite','b','fixture',?,1)`, store.NowMillis()+60000); err != nil {
		t.Fatal(err)
	}
	call("a", s.handleEnrollmentStatus, "invite", "", 404)
	call("a", s.handleCancelEnrollment, "invite", "", 404)
	if raw := call("b", s.handleEnrollmentStatus, "invite", "", 200); !strings.Contains(raw, `"pending"`) || strings.Contains(raw, "fixture") {
		t.Fatalf("unexpected enrollment state: %s", raw)
	}
	if raw := call("a", s.handleListBatches, "", "", 200); !strings.Contains(raw, "mine") || strings.Contains(raw, "theirs") {
		t.Fatalf("batch selection: %s", raw)
	}
	if raw := call("a", s.handleGetBatchReplicas, "mine", "", 200); !strings.Contains(raw, "aaaaaaaa") || strings.Contains(raw, "cccccccc") {
		t.Fatalf("replica selection: %s", raw)
	}
	call("a", s.handleGetBatchReplicas, "theirs", "", 404)
	call("a", s.handleReplicateBatch, "", `{"sourceRepoId":"ra","targetRepoId":"rb","batchId":"mine"}`, 404)
	call("a", s.handleReplicateBatch, "", `{"sourceRepoId":"rb","targetRepoId":"ra","batchId":"theirs","mode":"archive"}`, 404)
	call("a", s.handleCreateHook, "", `{"nodeId":"other","name":"hook","body":"unused"}`, 404)
	call("a", s.handleRunHook, "hook", "{}", 501)
	call("a", s.handleCreatePatrol, "", `{"repoId":"rb"}`, 404)
	call("a", s.handleRunPatrol, "foreign", "{}", 404)
	call("a", s.handleRunPatrol, "legacy", "{}", 404)
	call("a", s.handleCreateRelayRoute, "", `{"name":"test","sourceNodeId":"local","targetNodeId":"other","quotaBytes":100,"targetAddr":"unused"}`, 404)
	call("a", s.handleOpenRelaySession, "", `{"routeId":"legacy"}`, 404)
	call("b", s.handlePatchRelayRoute, "route", `{"quotaBytes":200}`, 404)
	frame := `{"sessionToken":"test-token","seq":1,"ciphertextB64":"YQ=="}`
	call("b", s.handleForwardRelayFrame, "session", frame, 404)
	call("b", s.handleCloseRelaySession, "session", "{}", 404)
	if raw := call("a", s.handleForwardRelayFrame, "session", frame, 200); !strings.Contains(raw, `"totalSessionUsed":1`) {
		t.Fatalf("unexpected quota accounting: %s", raw)
	}
	call("a", s.handleCloseRelaySession, "session", "{}", 200)
	call("a", s.handleCloseRelaySession, "session", "{}", 404)
}
