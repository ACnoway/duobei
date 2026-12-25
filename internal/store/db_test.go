package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ACnoway/duobei/internal/store"
)

func TestMigrationsAndConstraints(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	ver, err := db.SchemaVersion(ctx)
	if err != nil || ver != 11 {
		t.Fatalf("expected schema version 11, got %d (err=%v)", ver, err)
	}

	// Verify FK enforcement and negative constraints
	_, err = db.SQL.ExecContext(ctx, `INSERT INTO users(id,login,password_hash) VALUES('u1','admin','hash')`)
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	_, err = db.SQL.ExecContext(ctx, `INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES('n1','u1','local',X'0102','{}')`)
	if err != nil {
		t.Fatalf("insert node: %v", err)
	}
	_, err = db.SQL.ExecContext(ctx, `INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e1','u1','node_local','n1','{}')`)
	if err != nil {
		t.Fatalf("insert endpoint: %v", err)
	}
	// Negative: node_local endpoint without node_id must fail CHECK constraint
	if _, err = db.SQL.ExecContext(ctx, `INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e2','u1','node_local',NULL,'{}')`); err == nil {
		t.Fatalf("expected CHECK failure for node_local without node_id")
	}

	// Negative: schema version ahead of binary must refuse to open
	if _, err = db.SQL.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,checksum,applied_at) VALUES(999,'future.sql','abc',0)`); err != nil {
		t.Fatalf("insert fake future migration: %v", err)
	}
	if err = db.Migrate(ctx); !errors.Is(err, store.ErrSchemaAhead) {
		t.Fatalf("expected ErrSchemaAhead, got %v", err)
	}
}
