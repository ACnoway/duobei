package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type fixture struct {
	db         *store.DB
	v          *vault.Vault
	root, repo string
}

func (f fixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.db.SQL.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}
func newFixture(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	v := vault.New(db, filepath.Join(root, "key"))
	if err := v.InitAuto(t.Context()); err != nil {
		t.Fatal(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{db, v, root, filepath.Join(root, "repo")}
	f.exec(t, `INSERT INTO users(id,login,password_hash) VALUES('owner','actor','unused'),('other','unauthorized','unused')`)
	f.exec(t, `INSERT INTO endpoints(id,owner_id,kind,config_json) VALUES('ep','owner','local','{}')`)
	f.exec(t, `INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin,can_maintain,auto_clean_enabled) VALUES('r','ep',?,'local:r','managed',1,1)`, f.repo)
	f.exec(t, `INSERT INTO cleanup_policies(id,owner_id,repo_id,name,enabled,keep_latest_count,require_verified_remote,created_at) VALUES('policy','owner','r','test',1,0,0,1)`)
	return f
}
func (f fixture) run(ctx context.Context, actor string) (*AutoCleanResult, error) {
	return RunAutoCleanup(ctx, f.db, f.v, engine.NewResticEngine(), f.root, "policy", false, actor, "req", []string{f.root})
}
func (f fixture) assertNoHolds(t *testing.T) {
	t.Helper()
	var count int
	if err := f.db.SQL.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM maintenance_holds`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("remaining holds %d: %v", count, err)
	}
}
func TestPlanOwnerCompareAndSwap(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if _, err := PreviewPlan(ctx, f.db, "other", PreviewRequest{RepoID: "r"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("preview ownership: %v", err)
	}
	if _, err := f.run(ctx, "other"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("policy ownership: %v", err)
	}
	plan, err := PreviewPlan(ctx, f.db, "owner", PreviewRequest{RepoID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	run := func(actor string) error {
		_, err := ExecutePlan(ctx, f.db, f.v, engine.NewResticEngine(), f.root, plan.PlanID, plan.Digest, actor, false, []string{f.root})
		return err
	}
	if err := run("other"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("execution ownership: %v", err)
	}
	if err := f.db.WithTx(ctx, func(tx *sql.Tx) error { return store.AcquireMaintenanceTx(ctx, tx, "r", "other-maintenance") }); err != nil {
		t.Fatal(err)
	}
	if err := run("owner"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("busy plan: %v", err)
	}
	if res, err := f.run(ctx, "owner"); err != nil || res.BlockReason != "REPO_BUSY" {
		t.Fatalf("busy policy: %+v %v", res, err)
	}
	if err := store.ReleaseMaintenance(ctx, f.db, "r", "other-maintenance"); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- run("owner") }()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, ErrPlanStale) {
		t.Fatalf("expected exactly one winner: %v, %v", a, b)
	}
	f.assertNoHolds(t)
}
func TestArchiveEvidenceRequiresReadback(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('remote','ep','/other','local:other','managed')`)
	f.exec(t, `INSERT INTO batches(id,captured_at,complete,provenance) VALUES('b',1,1,'captured')`)
	f.exec(t, `INSERT INTO replicas(id,batch_id,repo_id,format,locator,state,meta_json) VALUES
		('src','b','r','restic','deadbeef','verified','{}'),
		('dst','b','remote','tar_zst','/other/example','verified','{"setId":"set"}')`)
	f.exec(t, `INSERT INTO checks(id,replica_id,kind,passed,checked_at,evidence_json) VALUES('c','dst','archive_readback',1,1,'{"setId":"set","sigVerified":true}')`)
	check := func(eligible bool) {
		t.Helper()
		items, err := evaluate(t.Context(), f.db, "owner", PreviewRequest{RepoID: "r", RequireVerifiedRemote: 1}, 0, 0, false)
		if err != nil || len(items) != 1 || (items[0].reason == "") != eligible {
			t.Fatalf("expected eligibility %v: %+v %v", eligible, items, err)
		}
	}
	check(false)
	f.exec(t, `UPDATE checks SET evidence_json=json_set(evidence_json,'$.readbackVersion',1,'$.manifestSha256',lower(hex(zeroblob(32))))`)
	check(true)
	f.exec(t, `UPDATE checks SET evidence_json=json_set(evidence_json,'$.setId','different')`)
	check(false)
}

func TestGuardFailureBlocksCleanup(t *testing.T) {
	for _, table := range []string{"protections", "deliveries", "checks", "chain_members"} {
		t.Run(table, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			plan, err := PreviewPlan(ctx, f.db, "owner", PreviewRequest{RepoID: "r", RequireVerifiedRemote: 1})
			if err != nil {
				t.Fatal(err)
			}
			f.exec(t, "DROP TABLE "+table)
			if _, err := PreviewPlan(ctx, f.db, "owner", PreviewRequest{RepoID: "r"}); err == nil {
				t.Fatal("preview ignored query failure")
			}
			if _, err := ExecutePlan(ctx, f.db, f.v, engine.NewResticEngine(), f.root, plan.PlanID, plan.Digest, "owner", false, []string{f.root}); err == nil {
				t.Fatal("execution ignored guard failure")
			}
			if _, err := f.run(ctx, "owner"); err == nil {
				t.Fatal("automatic cleanup ignored guard failure")
			}
			f.assertNoHolds(t)
		})
	}
}
func (f fixture) archive(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(f.repo, "archives", "batch", "set_a")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"part-000001", "manifest.json", "manifest.sig"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(t, `INSERT INTO batches(id,captured_at,complete,provenance) VALUES('batch',1,1,'captured')`)
	f.exec(t, `INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES('rep','batch','r','tar_zst',?,'verified')`, dir)
	f.exec(t, `INSERT INTO signing_keys(id,owner_id,public_key_b64,key_version,wrapped_key,sealed_private,created_at) VALUES('signer','owner','unused',1,x'00',x'00',1)`)
	for _, id := range []string{"set_a", "set_a2"} {
		base := filepath.Join(filepath.Dir(dir), id)
		f.exec(t, `INSERT INTO archive_sets(id,repo_id,batch_id,format,source_snapshot_id,signer_id,manifest_path,sig_path,state,part_count,created_at) VALUES(?,'r','batch','tar_zst','snap','signer',?,?,'verified',1,1)`, id, filepath.Join(base, "manifest.json"), filepath.Join(base, "manifest.sig"))
	}
	f.exec(t, `INSERT INTO archive_parts(set_id,ordinal,name,bytes,sha256,remote_path) VALUES('set_a',1,'part-000001',4,'unused',?)`, filepath.Join(dir, "part-000001"))
	return dir
}
func TestArchiveCleanupExactPaths(t *testing.T) {
	f := newFixture(t)
	dir := f.archive(t)
	f.exec(t, `UPDATE replicas SET locator=?`, f.root)
	if _, err := f.run(t.Context(), "owner"); err == nil {
		t.Fatal("accepted invalid locator")
	}
	f.exec(t, `UPDATE replicas SET locator=?`, dir)
	extra := filepath.Join(dir, "unregistered")
	if err := os.WriteFile(extra, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run(t.Context(), "owner"); err == nil {
		t.Fatal("removed directory with extra file")
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	if res, err := f.run(t.Context(), "owner"); err != nil || len(res.Forgotten) != 1 {
		t.Fatalf("expected single set deletion: %+v %v", res, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("archive not removed: %v", err)
	}
	var count int
	if err := f.db.SQL.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_sets WHERE state='forgotten'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unexpected updated sets %d: %v", count, err)
	}
	f.assertNoHolds(t)
}
func TestArchiveCleanupRejectsSymlink(t *testing.T) {
	f := newFixture(t)
	dir := f.archive(t)
	external := filepath.Join(t.TempDir(), "set_a")
	if err := os.Rename(dir, external); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, dir); err != nil {
		t.Skip(err)
	}
	if _, err := f.run(t.Context(), "owner"); err == nil {
		t.Fatal("accepted linked directory")
	}
	if _, err := os.Stat(filepath.Join(external, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	f.assertNoHolds(t)
}
