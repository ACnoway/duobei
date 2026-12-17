package archive_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/ACnoway/duobei/internal/archive"
)

func TestIncrementalArchiveChainZeroCacheIntermediateRestoreAndTamperImpact(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "source")
	baseDir := filepath.Join(tmp, "chains")

	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) {
		p := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	// v1 (full baseline)
	writeFile("app/config.json", `{"version":1}`)
	writeFile("app/keep.txt", "unchanged-from-v1")
	writeFile("app/obsolete.txt", "will-be-deleted-in-v2")

	r1, err := archive.AppendChainVersion(ctx, archive.AppendChainSpec{
		ChainID:            "chn_test",
		SourceDir:          srcDir,
		BaseDir:            baseDir,
		Format:             archive.FormatTarZstAge,
		FullIntervalDays:   7,
		MaxIncrementals:    5,
		MaxPartBytes:       4096,
		AgeRecipientPubKey: ageID.Recipient().String(),
		RecipientID:        "age-key-1",
		SignerID:           "sgn-1",
		SigningPrivKey:     priv,
	})
	if err != nil {
		t.Fatalf("append v1: %v", err)
	}
	if !r1.StartedFull || r1.Manifest.Kind != "full" || r1.Manifest.VersionNo != 1 {
		t.Fatalf("expected v1 full baseline, got %+v", r1.Manifest)
	}

	// v2 (incremental: modify config, delete obsolete.txt, add v2.txt)
	writeFile("app/config.json", `{"version":2}`)
	writeFile("app/v2.txt", "added-in-v2")
	_ = os.Remove(filepath.Join(srcDir, "app", "obsolete.txt"))

	r2, err := archive.AppendChainVersion(ctx, archive.AppendChainSpec{
		ChainID:            "chn_test",
		SourceDir:          srcDir,
		BaseDir:            baseDir,
		Format:             archive.FormatTarZstAge,
		FullIntervalDays:   7,
		MaxIncrementals:    5,
		MaxPartBytes:       4096,
		AgeRecipientPubKey: ageID.Recipient().String(),
		RecipientID:        "age-key-1",
		SignerID:           "sgn-1",
		SigningPrivKey:     priv,
	})
	if err != nil {
		t.Fatalf("append v2: %v", err)
	}
	if r2.StartedFull || r2.Manifest.Kind != "incremental" || r2.Manifest.VersionNo != 2 {
		t.Fatalf("expected v2 incremental, got %+v", r2.Manifest)
	}
	if r2.ChangedFiles != 2 || r2.DeletedFiles != 1 {
		t.Fatalf("expected 2 changed & 1 deleted in v2, got changed=%d deleted=%d", r2.ChangedFiles, r2.DeletedFiles)
	}

	// v3 (incremental: modify config to v3, add v3-only.txt)
	writeFile("app/config.json", `{"version":3}`)
	writeFile("app/v3-only.txt", "only-in-v3")

	r3, err := archive.AppendChainVersion(ctx, archive.AppendChainSpec{
		ChainID:            "chn_test",
		SourceDir:          srcDir,
		BaseDir:            baseDir,
		Format:             archive.FormatTarZstAge,
		FullIntervalDays:   7,
		MaxIncrementals:    5,
		MaxPartBytes:       4096,
		AgeRecipientPubKey: ageID.Recipient().String(),
		RecipientID:        "age-key-1",
		SignerID:           "sgn-1",
		SigningPrivKey:     priv,
	})
	if err != nil {
		t.Fatalf("append v3: %v", err)
	}
	if r3.Manifest.Kind != "incremental" || r3.Manifest.VersionNo != 3 {
		t.Fatalf("expected v3 incremental, got %+v", r3.Manifest)
	}

	// Zero-cache clean restore of INTERMEDIATE version v2
	chainDir := filepath.Join(baseDir, "chn_test")
	restoreV2Dir := filepath.Join(tmp, "restore-v2")
	resV2, err := archive.RestoreChainVersion(ctx, archive.RestoreChainSpec{
		ChainDir:         chainDir,
		VersionNo:        2,
		TargetDir:        restoreV2Dir,
		TrustedPublicKey: pub,
		AgePrivateKey:    ageID.String(),
	})
	if err != nil {
		t.Fatalf("zero-cache restore v2 failed: %v", err)
	}
	if resV2.ReplayedSteps != 2 || resV2.RestoredFiles != 3 {
		t.Fatalf("unexpected v2 restore summary: %+v", resV2)
	}
	cfgBytes, _ := os.ReadFile(filepath.Join(restoreV2Dir, "app", "config.json"))
	if string(cfgBytes) != `{"version":2}` {
		t.Fatalf("expected v2 config content, got %q", string(cfgBytes))
	}
	if _, err := os.Stat(filepath.Join(restoreV2Dir, "app", "obsolete.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file obsolete.txt should not exist in restored v2")
	}
	if _, err := os.Stat(filepath.Join(restoreV2Dir, "app", "v3-only.txt")); !os.IsNotExist(err) {
		t.Fatalf("future file v3-only.txt should not exist in restored v2")
	}

	// Simulate missing middle volume: remove v2's part-000001
	if err := os.Remove(filepath.Join(r2.VersionDir, r2.Manifest.Parts[0].Name)); err != nil {
		t.Fatal(err)
	}

	impact, err := archive.InspectChainImpact(chainDir, pub)
	if err != nil {
		t.Fatalf("inspect chain impact: %v", err)
	}
	if impact.OverallState != "degraded" || !impact.NeedsNewBaseline {
		t.Fatalf("expected degraded chain needing new baseline, got %+v", impact)
	}
	if len(impact.HealthyVersions) != 1 || impact.HealthyVersions[0] != 1 {
		t.Fatalf("expected only v1 healthy, got %v", impact.HealthyVersions)
	}
	if len(impact.AffectedVersions) != 2 || impact.AffectedVersions[0] != 2 || impact.AffectedVersions[1] != 3 {
		t.Fatalf("expected affected versions [2,3], got %v", impact.AffectedVersions)
	}

	// Next append MUST automatically start a new full baseline v4 WITHOUT forging broken history v2/v3
	writeFile("app/config.json", `{"version":4}`)
	r4, err := archive.AppendChainVersion(ctx, archive.AppendChainSpec{
		ChainID:            "chn_test",
		SourceDir:          srcDir,
		BaseDir:            baseDir,
		Format:             archive.FormatTarZstAge,
		FullIntervalDays:   7,
		MaxIncrementals:    5,
		MaxPartBytes:       4096,
		AgeRecipientPubKey: ageID.Recipient().String(),
		RecipientID:        "age-key-1",
		SignerID:           "sgn-1",
		SigningPrivKey:     priv,
	})
	if err != nil {
		t.Fatalf("append v4 new baseline: %v", err)
	}
	if !r4.StartedFull || r4.Manifest.Kind != "full" || r4.Manifest.VersionNo != 4 || r4.Manifest.BaseVersionNo != 4 {
		t.Fatalf("expected fresh full baseline v4, got %+v", r4.Manifest)
	}

	// Verify old broken history v2/v3 is NOT forged as healthy after new baseline v4
	impactAfter, err := archive.InspectChainImpact(chainDir, pub)
	if err != nil {
		t.Fatal(err)
	}
	if len(impactAfter.HealthyVersions) != 2 || impactAfter.HealthyVersions[0] != 1 || impactAfter.HealthyVersions[1] != 4 {
		t.Fatalf("expected healthy [1,4] after new baseline, got %v", impactAfter.HealthyVersions)
	}
	if len(impactAfter.AffectedVersions) != 2 || impactAfter.AffectedVersions[0] != 2 || impactAfter.AffectedVersions[1] != 3 {
		t.Fatalf("old broken history [2,3] must NOT be forged, got %v", impactAfter.AffectedVersions)
	}

	// Restore new baseline v4 cleanly
	restoreV4Dir := filepath.Join(tmp, "restore-v4")
	resV4, err := archive.RestoreChainVersion(ctx, archive.RestoreChainSpec{
		ChainDir:         chainDir,
		VersionNo:        4,
		TargetDir:        restoreV4Dir,
		TrustedPublicKey: pub,
		AgePrivateKey:    ageID.String(),
	})
	if err != nil {
		t.Fatalf("restore v4 failed: %v", err)
	}
	if resV4.ReplayedSteps != 1 {
		t.Fatalf("expected 1 replay step for full baseline v4, got %d", resV4.ReplayedSteps)
	}
	cfg4, _ := os.ReadFile(filepath.Join(restoreV4Dir, "app", "config.json"))
	if string(cfg4) != `{"version":4}` {
		t.Fatalf("expected v4 config, got %q", string(cfg4))
	}
}
