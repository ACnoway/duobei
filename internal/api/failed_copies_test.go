package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/store"
)

func TestFailedCopyPages(t *testing.T) {
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := db.SQL.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id,login,password_hash) VALUES('u','admin','h'),('v','other','h');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES('n','u','node',X'01','{}');
		INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e','u','node_local','n','{}');
		INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('src','e','src','src','managed'),('dst','e','dst','dst','managed');
		INSERT INTO flows(id,owner_id,name) VALUES('f','u','task');
		INSERT INTO flow_versions(flow_id,rev,digest,created_at,author_id) VALUES('f',1,'one',1,'u'),('f',2,'two',2,'u');
		UPDATE flows SET active_rev=1;
		INSERT INTO flow_steps VALUES('f',1,'copy','replicate','n','src','dst','{}');
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<21)
		INSERT INTO batches(id,flow_id,captured_at,complete,provenance) SELECT printf('b%02d',n),'f',100,1,'captured' FROM seq;
		INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) SELECT 'p'||id,id,'src','restic',id,'verified_upload' FROM batches;
		INSERT INTO deliveries(flow_id,rev,step_id,target_id,batch_id,state,required,source_replica_id,retry_at)
		SELECT 'f',1,'copy','dst',id,'failed',1,'p'||id,300 FROM batches;`)
	s := &Server{db: db}
	type page struct {
		Items []struct {
			BatchID string
			RetryAt *int64
		}
		NextCursor string
	}
	get := func(user, cursor string, status int) page {
		t.Helper()
		ctx := context.WithValue(t.Context(), ctxSessionKey{}, &auth.Session{UserID: user})
		r := httptest.NewRequestWithContext(ctx, "GET", "/api/v1/flows/f/failed-copies?cursor="+cursor, nil)
		r.SetPathValue("id", "f")
		w := httptest.NewRecorder()
		s.handleFailedCopies(w, r)
		var p page
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &p) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return p
	}
	get("v", "", 404)
	get("u", "!", 400)
	first := get("u", "", 200)
	if len(first.Items) != 20 || first.NextCursor == "" || first.Items[19].BatchID != "b02" || first.Items[0].RetryAt == nil || *first.Items[0].RetryAt != 300 {
		t.Fatalf("first page: %+v", first)
	}
	// Even the row at the page boundary can cease to be a failure.
	exec(`UPDATE deliveries SET state='transferring',retry_at=NULL WHERE batch_id='b02'; UPDATE flows SET active_rev=2`)
	get("v", first.NextCursor, 404)
	last := get("u", first.NextCursor, 200)
	if len(last.Items) != 1 || last.NextCursor != "" || last.Items[0].BatchID != "b01" || last.Items[0].RetryAt != nil {
		t.Fatalf("retired revision: %+v", last)
	}
}
