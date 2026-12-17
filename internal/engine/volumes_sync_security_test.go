package engine

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/store"
)

func TestVolumeHelperPolicy(t *testing.T) {
	for _, name := range []string{"", "-vol", ".vol", "_vol", " vol", "vol ", "a/b", "vol:ro", "a,b", strings.Repeat("a", 129)} {
		if validateVolumeName(name) == nil {
			t.Errorf("accepted volume name %q", name)
		}
	}
	for _, name := range []string{"a", "0-test.1_A", strings.Repeat("A", 128)} {
		if err := validateVolumeName(name); err != nil {
			t.Errorf("rejected volume name %q: %v", name, err)
		}
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, pin := range []string{"", "alpine:3.20", "other@" + digest, digest[:len(digest)-1], digest + " ", strings.ToUpper(digest)} {
		t.Setenv("DUOBEI_DOCKER_HELPER_DIGEST", pin)
		if _, err := volumeHelperImage(); err == nil {
			t.Errorf("accepted invalid digest %q", pin)
		}
	}
	t.Setenv("DUOBEI_DOCKER_HELPER_DIGEST", digest)
	image, err := volumeHelperImage()
	if err != nil || image != "docker.io/library/alpine@"+digest {
		t.Fatalf("helper: %q, %v", image, err)
	}
	for _, ro := range []bool{true, false} {
		args := volumeHelperArgs(image, "test", ro, "tar")
		mount := "type=volume,src=test,dst=/volume,volume-nocopy"
		if ro {
			mount += ",readonly"
		}
		if !slices.Contains(args, "--pull=never") || slices.Contains(args, "-v") || slices.Contains(args, "-i") == ro ||
			!slices.Equal(args[len(args)-5:], []string{"--mount", mount, "--", image, "tar"}) {
			t.Errorf("unexpected helper arguments %q", args)
		}
	}
}

func TestVolumePathsFailClosed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DUOBEI_DOCKER_HELPER_DIGEST", "")
	root := t.TempDir()
	archive := filepath.Join(root, "new", "volume.tar")
	if err := ExportDockerVolume(t.Context(), VolumeExportSpec{VolumeName: "test", OutputTar: archive, AllowedRoots: []string{root}}); err == nil {
		t.Fatal("export accepted missing digest")
	}
	if _, err := os.Stat(filepath.Dir(archive)); !os.IsNotExist(err) {
		t.Fatalf("export modified filesystem without trusted image: %v", err)
	}
	spec := VolumeRebuildSpec{TargetVolumeName: "test", ArchiveTar: archive, AllowedRoots: []string{t.TempDir()}}
	if _, err := RebuildDockerVolumeToNewName(t.Context(), spec); !errors.Is(err, agent.ErrPathNotAllowed) {
		t.Fatalf("archive roots not enforced: %v", err)
	}
	spec.AllowedRoots, spec.ProtectedPaths = []string{root}, []string{filepath.Dir(archive)}
	if _, err := RebuildDockerVolumeToNewName(t.Context(), spec); !errors.Is(err, agent.ErrPathOverlap) {
		t.Fatalf("protected archive not rejected: %v", err)
	}
}

func TestRawSyncRejectsPlaintextDowngradeAndInvalidPaths(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "output")
	spec := RawSyncSpec{SourcePath: src, TargetPath: dst, AllowedSources: []string{src}, AllowedRestores: []string{dst}}
	check := func(want error) {
		t.Helper()
		if _, err := PreviewRawFileSync(t.Context(), nil, spec); !errors.Is(err, want) {
			t.Fatalf("preview error = %v, want %v", err, want)
		}
		if _, err := ExecuteRawFileSync(t.Context(), nil, spec); !errors.Is(err, want) {
			t.Fatalf("execution error = %v, want %v", err, want)
		}
	}
	spec.CryptEnabled = true
	for _, engine := range []string{SyncEngineRclone, SyncEngineRsync} {
		spec.Engine = engine
		check(ErrSyncCryptUnsupported)
	}
	spec.CryptEnabled = false
	spec.AllowedSources = nil
	check(agent.ErrPathNotAllowed)
	spec.AllowedSources, spec.AllowedRestores = []string{src}, []string{src}
	check(agent.ErrPathNotAllowed)
	spec.AllowedRestores, spec.ProtectedPaths = []string{dst}, []string{filepath.Join(dst, "private")}
	check(agent.ErrPathOverlap)
	spec.ProtectedPaths, spec.AllowedRestores, spec.TargetPath = nil, []string{src}, filepath.Join(src, "nested")
	check(agent.ErrPathOverlap)
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("denied sync created target: %v", err)
	}
}

func TestRawSyncMirrorBindsFileContents(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	src, dst := t.TempDir(), t.TempDir()
	spec := RawSyncSpec{Engine: SyncEngineRclone, Mode: SyncModeMirror, SourcePath: src, TargetPath: dst, AllowedSources: []string{src}, AllowedRestores: []string{dst}}
	if err := os.Mkdir(filepath.Join(src, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(src, "nested", "data")
	extra := filepath.Join(dst, "extra")
	for _, path := range []string{source, extra} {
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func() {
		t.Helper()
		preview, err := PreviewRawFileSync(t.Context(), nil, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.ConfirmedDigest = preview.Digest
	}
	for _, path := range []string{source, extra} {
		confirm()
		if err := os.WriteFile(path, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ExecuteRawFileSync(t.Context(), nil, spec); !errors.Is(err, ErrMirrorPreviewStale) {
			t.Fatalf("modified file did not invalidate preview: %v", err)
		}
	}
	confirm()
	if _, err := ExecuteRawFileSync(t.Context(), nil, spec); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "nested", "data")); err != nil || string(data) != "new" {
		t.Fatalf("confirmed copy: %q, %v", data, err)
	}
	if _, err := os.Stat(extra); !os.IsNotExist(err) {
		t.Fatalf("confirmed deletion: %v", err)
	}
}

func TestRawSyncRepoAliasesAndNestedLinks(t *testing.T) {
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	db := &store.DB{SQL: conn}
	repo, src, dst := t.TempDir(), t.TempDir(), t.TempDir()
	if err := AssertNotSnapshotRepoPath(t.Context(), db, src); err == nil {
		t.Fatal("ignored repository query failure")
	}
	if _, err := conn.Exec(`CREATE TABLE repositories(locator TEXT, physical_key TEXT, detached_at INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO repositories(locator, physical_key) VALUES(?,?)`, repo, "local:"+repo); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dst, "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := AssertNotSnapshotRepoPath(t.Context(), db, filepath.Join(alias, "new")); !errors.Is(err, ErrSnapshotRepoForbidden) {
		t.Fatalf("repository alias: %v", err)
	}
	spec := RawSyncSpec{Engine: SyncEngineRsync, SourcePath: src, TargetPath: dst, AllowedSources: []string{src}, AllowedRestores: []string{dst}}
	if _, err := PreviewRawFileSync(t.Context(), db, spec); err == nil {
		t.Fatal("accepted nested link in target")
	}
}
