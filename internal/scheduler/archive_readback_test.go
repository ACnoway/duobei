package scheduler

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/store"
)

func TestArchiveReadbackEvidence(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.SQL.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	dir := filepath.Join(root, "archives", "batch", "set")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO users(id,login,password_hash) VALUES('u','user','hash')`)
	exec(`INSERT INTO endpoints(id,owner_id,kind,config_json) VALUES('ep','u','local','{}')`)
	exec(`INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin,can_write) VALUES('dst','ep',?,'local:dst','managed',1)`, root)
	exec(`INSERT INTO batches(id,captured_at,complete,provenance) VALUES('batch',1000,1,'duobei')`)
	exec(`INSERT INTO signing_keys(id,owner_id,public_key_b64,key_version,wrapped_key,sealed_private,created_at) VALUES('key','u',?,1,x'00',x'00',1)`, base64.StdEncoding.EncodeToString(pub))
	exec(`INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('src','ep','source','local:src','managed')`)
	claim := func() { exec(`INSERT INTO maintenance_holds VALUES('src','copy',1),('dst','copy',1)`) }
	claim()
	spec := replication{owner: "u", holder: "copy", ReplicationSpec: ReplicationSpec{
		BatchID: "batch", SourceRepoID: "src", TargetRepoID: "dst", Format: archive.FormatTarZstAge, RecipientID: "recipient"}}
	build := archive.BuildSpec{SetID: "set", OutputSetDir: dir, SourceSnapshotID: "abcd1234", SignerID: "key", CapturedAt: time.Unix(1, 0)}
	m := archive.Manifest{Schema: 1, SetID: "set", BatchID: "batch", Format: spec.Format, SourceSnapshotID: build.SourceSnapshotID,
		CapturedAt: build.CapturedAt.UTC().Format(time.RFC3339), RecipientID: spec.RecipientID, SignerID: build.SignerID}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, data := range []string{"part1", "part2"} {
		name := fmt.Sprintf("part-%06d", i+1)
		write(name, []byte(data))
		m.Parts = append(m.Parts, archive.PartMeta{Index: i + 1, Name: name, Bytes: 5, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))})
	}
	result := &archive.BuildResult{Manifest: m, ManifestPath: filepath.Join(dir, "manifest.json"), SigPath: filepath.Join(dir, "manifest.sig"), TotalBytes: 10}
	sign := func(manifest archive.Manifest) string {
		t.Helper()
		raw, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		write("manifest.json", raw)
		write("manifest.sig", []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))+"\n"))
		return fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	fail := func(reason string) {
		t.Helper()
		if res, err := spec.recordArchiveReplica(ctx, db, build, result); err == nil || res != nil {
			t.Fatalf("%s incorrectly returned success: %+v", reason, res)
		}
		for _, table := range []string{"archive_sets", "archive_parts", "replicas", "checks", "deliveries"} {
			var n int
			if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
				t.Fatalf("%s left %d rows in %s: %v", reason, n, table, err)
			}
		}
	}
	other := m
	other.BatchID = "other"
	sign(other)
	fail("signed manifest from another batch")
	sign(m)
	write("manifest.sig", []byte("invalid"))
	fail("invalid signature")
	digest := sign(m)
	write(m.Parts[1].Name, []byte("bad"))
	fail("truncated second part")
	write(m.Parts[1].Name, []byte("partX"))
	fail("same-size corrupt second part")
	write(m.Parts[1].Name, []byte("part2"))
	exec(`CREATE TRIGGER ignore_check BEFORE INSERT ON checks BEGIN SELECT RAISE(IGNORE); END`)
	fail("ignored verification insert")
	exec(`DROP TRIGGER ignore_check`)
	spec.FlowID, spec.StepID = "missing", "missing"
	fail("failed delivery insert")
	spec.FlowID, spec.StepID = "", ""
	res, err := spec.recordArchiveReplica(ctx, db, build, result)
	if err != nil || res.State != "verified" {
		t.Fatalf("verified set: %+v %v", res, err)
	}
	var raw string
	if err := db.SQL.QueryRowContext(ctx, `SELECT evidence_json FROM checks WHERE replica_id=? AND kind='archive_readback' AND passed=1`, res.ReplicaID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var ev archive.ReadbackEvidence
	if err := json.Unmarshal([]byte(raw), &ev); err != nil || ev.ReadbackVersion != 1 || ev.ManifestSHA256 != digest || ev.SetID != "set" || !ev.SigVerified || ev.Parts != 2 || ev.TotalBytes != 10 {
		t.Fatalf("unexpected readback evidence: %s (%v)", raw, err)
	}
	// A destination that cannot be read back remains explicitly unverified.
	spec.SkipReadback = true
	build.SetID = "second"
	build.OutputSetDir = filepath.Join(root, "archives", "batch", build.SetID)
	result.Manifest.SetID = build.SetID
	result.ManifestPath = filepath.Join(build.OutputSetDir, "manifest.json")
	result.SigPath = filepath.Join(build.OutputSetDir, "manifest.sig")
	claim()
	res, err = spec.recordArchiveReplica(ctx, db, build, result)
	if err != nil || res.State != "unverified" {
		t.Fatalf("skipped readback: %+v %v", res, err)
	}
	var count int
	if err := db.SQL.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM checks WHERE replica_id=?) +
		(SELECT COUNT(verified_at) FROM archive_sets WHERE id=?) + (SELECT COUNT(verified_at) FROM archive_parts WHERE set_id=?)`,
		res.ReplicaID, build.SetID, build.SetID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected evidence for unverified replica: %d %v", count, err)
	}
}
