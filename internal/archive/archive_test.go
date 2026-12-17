package archive_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/scheduler"
)

func TestThreeOfflineArchiveFormatsTamperRepairAndFallbackRules(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}

	ctx := context.Background()
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	repoDir := filepath.Join(root, "repo")
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(filepath.Join(srcDir, "文档"), 0o755)
	_ = os.MkdirAll(workDir, 0o755)

	// Create payload large enough to span multiple 16 KiB parts
	payload := make([]byte, 40*1024)
	for i := range payload {
		payload[i] = byte((i * 13 + 5) % 251)
	}
	_ = os.WriteFile(filepath.Join(srcDir, "data.bin"), payload, 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "文档", "记录.txt"), []byte("三种归档格式一致性验证\n"), 0o644)

	resticEng := engine.NewResticEngine()
	if _, err := resticEng.InitManaged(ctx, repoDir, "src-pass-123", filepath.Join(workDir, "cache")); err != nil {
		t.Fatalf("init repo: %v", err)
	}
	bk, err := resticEng.Backup(ctx, engine.BackupSpec{
		RepoPath: repoDir, Password: "src-pass-123", CacheDir: filepath.Join(workDir, "cache"), WorkDir: workDir,
		Paths: []string{srcDir},
	}, nil)
	if err != nil || !bk.Complete {
		t.Fatalf("backup failed: %v %+v", err, bk)
	}

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	ageIdent, _ := age.GenerateX25519Identity()
	wrongAgeIdent, _ := age.GenerateX25519Identity()

	// 1. Plaintext tar_zst without AllowPlaintext must be rejected
	if _, err := archive.BuildSignedArchiveSet(ctx, resticEng, archive.BuildSpec{
		SetID: "set_deny", BatchID: "b1", Format: archive.FormatTarZst, AllowPlaintext: false,
		SrcRepoPath: repoDir, SrcRepoPassword: "src-pass-123", SourceSnapshotID: bk.SnapshotID,
		OutputSetDir: filepath.Join(root, "out-deny"), WorkDir: workDir, SignerID: "s1", SigningPrivKey: priv,
	}); !errors.Is(err, archive.ErrPlaintextNotAllowed) {
		t.Fatalf("expected ErrPlaintextNotAllowed, got %v", err)
	}

	// 2. Build all 3 formats & independently restore each
	cases := []struct {
		name   string
		format string
		allowP bool
	}{
		{"plain", archive.FormatTarZst, true},
		{"age", archive.FormatTarZstAge, false},
		{"restic_tar", archive.FormatResticTar, false},
	}

	for _, tc := range cases {
		setDir := filepath.Join(root, "set-"+tc.name)
		res, err := archive.BuildSignedArchiveSet(ctx, resticEng, archive.BuildSpec{
			SetID: "set_" + tc.name, BatchID: "b1", CapturedAt: time.Now().UTC(),
			Format: tc.format, AllowPlaintext: tc.allowP,
			SrcRepoPath: repoDir, SrcRepoPassword: "src-pass-123", SourceSnapshotID: bk.SnapshotID,
			OutputSetDir: setDir, WorkDir: workDir, MaxPartBytes: 16 * 1024,
			AgeRecipientPubKey: ageIdent.Recipient().String(), RecipientID: "age1",
			TargetRepoPassword: "isolated-restic-pass", SignerID: "s1", SigningPrivKey: priv,
		})
		if err != nil {
			t.Fatalf("build %s failed: %v", tc.name, err)
		}
		if len(res.Manifest.Parts) < 2 && tc.format != archive.FormatTarZst {
			t.Logf("%s produced %d part(s), %d bytes", tc.name, len(res.Manifest.Parts), res.TotalBytes)
		}

		// Sync to remote dir, delete part-000001 to simulate missing part, verify restore rejects, then repair only missing part!
		remoteDir := filepath.Join(root, "remote-"+tc.name)
		if _, err := archive.SyncPartsResumable(setDir, remoteDir, pub); err != nil {
			t.Fatalf("initial sync %s: %v", tc.name, err)
		}
		_ = os.Remove(filepath.Join(remoteDir, "part-000001"))
		if _, err := archive.VerifyAndRestoreArchive(ctx, resticEng, archive.RestoreSpec{
			SetDir: remoteDir, TargetDir: filepath.Join(root, "fail-missing-"+tc.name), WorkDir: workDir,
			TrustedPublicKey: pub, AgePrivateKey: ageIdent.String(), ResticRepoPassword: "isolated-restic-pass",
		}); !errors.Is(err, archive.ErrPartMissingOrCorrupt) {
			t.Fatalf("%s: expected ErrPartMissingOrCorrupt on missing part, got %v", tc.name, err)
		}

		// Resumable repair uploads ONLY the 1 missing part
		rep, err := archive.SyncPartsResumable(setDir, remoteDir, pub)
		if err != nil || rep.UploadedParts != 1 {
			t.Fatalf("%s repair expected 1 uploaded part, got %+v err=%v", tc.name, rep, err)
		}

		// Wrong age key must fail for tar_zst_age
		if tc.format == archive.FormatTarZstAge {
			if _, err := archive.VerifyAndRestoreArchive(ctx, resticEng, archive.RestoreSpec{
				SetDir: remoteDir, TargetDir: filepath.Join(root, "fail-age"), WorkDir: workDir,
				TrustedPublicKey: pub, AgePrivateKey: wrongAgeIdent.String(),
			}); err == nil {
				t.Fatalf("expected wrong age key to fail decryption")
			}
		}

		// Valid independent restore
		restoreDir := filepath.Join(root, "restored-"+tc.name)
		if _, err := archive.VerifyAndRestoreArchive(ctx, resticEng, archive.RestoreSpec{
			SetDir: remoteDir, TargetDir: restoreDir, WorkDir: workDir,
			TrustedPublicKey: pub, AgePrivateKey: ageIdent.String(), ResticRepoPassword: "isolated-restic-pass",
		}); err != nil {
			t.Fatalf("%s restore failed: %v", tc.name, err)
		}

		// Verify Chinese file restored intact
		found := false
		_ = filepath.Walk(restoreDir, func(p string, info os.FileInfo, e error) error {
			if e == nil && !info.IsDir() && filepath.Base(p) == "记录.txt" {
				b, _ := os.ReadFile(p)
				if string(b) == "三种归档格式一致性验证\n" {
					found = true
				}
			}
			return nil
		})
		if !found {
			t.Fatalf("%s: restored Chinese file missing or content mismatch", tc.name)
		}

		// Tampering with manifest.sig must be rejected
		_ = os.WriteFile(filepath.Join(remoteDir, "manifest.sig"), []byte("AAAA\n"), 0o640)
		if _, err := archive.VerifyAndRestoreArchive(ctx, resticEng, archive.RestoreSpec{
			SetDir: remoteDir, TargetDir: filepath.Join(root, "fail-sig-"+tc.name), WorkDir: workDir,
			TrustedPublicKey: pub, AgePrivateKey: ageIdent.String(), ResticRepoPassword: "isolated-restic-pass",
		}); !errors.Is(err, archive.ErrSignatureInvalid) {
			t.Fatalf("%s: expected ErrSignatureInvalid on tampered signature, got %v", tc.name, err)
		}
	}

	// 3. Verify mode fallback decision rules (V09)
	pol := scheduler.ModePolicy{Mode: "auto", AllowFallback: true, Encrypted: true, ArchiveFormat: archive.FormatTarZst, TrafficBudgetBytes: 100 << 20}
	d1 := scheduler.DecideTransferMode(pol, "lock_failed", 10<<20, 50<<20)
	if d1.Action != "fallback_archive" || d1.EffectiveFormat != archive.FormatResticTar {
		t.Fatalf("encrypted branch must NEVER auto-fallback to plaintext tar_zst, got %+v", d1)
	}
	dAuth := scheduler.DecideTransferMode(pol, "auth_expired", 10<<20, 50<<20)
	if dAuth.Action != "reauth_required" {
		t.Fatalf("auth failure must require reauth, got %+v", dAuth)
	}
	dBudget := scheduler.DecideTransferMode(pol, "lock_failed", 200<<20, 50<<20)
	if dBudget.Action != "paused_over_budget" {
		t.Fatalf("over-budget fallback must pause, got %+v", dBudget)
	}
}
