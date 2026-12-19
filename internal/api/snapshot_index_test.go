package api

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
)

func TestSnapshotIndexAtomic(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SQL.ExecContext(ctx, `
		INSERT INTO users(id,login,password_hash) VALUES('u','admin','hash');
		INSERT INTO endpoints(id,owner_id,kind,config_json) VALUES('ep','u','local','{}');
		INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('repo','ep','local','local','imported');
	`); err != nil {
		t.Fatal(err)
	}
	index := func(snaps ...engine.Snapshot) error {
		return db.WithTx(ctx, func(tx *sql.Tx) error { return indexSnapshots(ctx, tx, "repo", snaps) })
	}
	first := engine.Snapshot{ID: strings.Repeat("a", 64), Time: "2024-01-01T08:00:00.123456+08:00"}
	second := engine.Snapshot{ID: strings.Repeat("b", 64), Time: "2024-01-02T00:00:00Z"}
	for _, bad := range []engine.Snapshot{
		{ID: second.ID, Time: "not a timestamp"},
		{ID: "deadbeef", Time: second.Time},
		{ID: strings.Repeat("z", 64), Time: second.Time},
		first,
	} {
		if err := index(first, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
		var rows int
		if err := db.SQL.QueryRow(`SELECT (SELECT count(*) FROM batches)+(SELECT count(*) FROM replicas)`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("partial snapshot index: %d rows, %v", rows, err)
		}
	}
	if err := index(first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE replicas SET state='forgotten'`); err != nil {
		t.Fatal(err)
	}
	if err := index(first, second); err != nil {
		t.Fatal(err)
	}
	var total, forgotten int
	var earliest int64
	if err := db.SQL.QueryRow(`SELECT count(*),sum(r.state='forgotten'),min(b.captured_at)
		FROM replicas r JOIN batches b ON b.id=r.batch_id`).Scan(&total, &forgotten, &earliest); err != nil || total != 2 || forgotten != 1 || earliest != 1704067200123 {
		t.Fatalf("total=%d forgotten=%d earliest=%d: %v", total, forgotten, earliest, err)
	}
}

func TestRepoAccessRequiresOwnedLocalNodeAndCredential(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SQL.ExecContext(ctx, `
		INSERT INTO users(id,login,password_hash) VALUES('a','alice','hash'),('b','bob','hash');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,is_local) VALUES
		('local','a','local',x'01','{}',1),('remote','a','remote',x'02','{}',0),('other','b','other',x'03','{}',1);
		INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES
		('e','a','node_local','local','{}'),('r','a','node_local','remote','{}'),('mixed','a','node_local','other','{}'),('foreign','b','node_local','other','{}');
		INSERT INTO credentials(id,owner_id,kind,version,key_version,wrapped_key,sealed_value,revoked_at) VALUES
		('mine','a','restic_password',1,1,x'01',x'02',NULL),('old','a','restic_password',1,1,x'01',x'02',1),('theirs','b','restic_password',1,1,x'01',x'02',NULL);
	`); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"e", ""}, {"e", "mine"}, {"e", "old"}, {"e", "theirs"}, {"r", ""}, {"mixed", ""}, {"foreign", ""}} {
		want := pair[0] == "e" && (pair[1] == "" || pair[1] == "mine")
		if err := checkRepoAccess(ctx, db.SQL, "a", pair[0], pair[1]); (err == nil) != want {
			t.Fatalf("endpoint %s credential %s: %v", pair[0], pair[1], err)
		}
	}
}
