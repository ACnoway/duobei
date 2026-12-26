package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestResticSnapshotID(t *testing.T) {
	for _, id := range []string{"aBcD0123", "123456789", strings.Repeat("f", 64)} {
		if err := ValidateSnapshotID(id); err != nil {
			t.Errorf("valid ID %q: %v", id, err)
		}
	}
	for _, id := range []string{"", "latest", "1234567", strings.Repeat("0", 65), "1234567g", " abcdef12", "abcdef12\n", "abcdef12:/dir", "--verbose"} {
		if !errors.Is(ValidateSnapshotID(id), ErrInvalidSnapshotID) {
			t.Errorf("accepted invalid ID %q", id)
		}
	}
}

func TestResticRejectsInvalidIDBeforeSideEffects(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cache, target := filepath.Join(root, "cache"), filepath.Join(root, "target")
	r := &ResticEngine{Binary: filepath.Join(root, "unused")}
	const bad = "--verbose"
	check := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalidSnapshotID) {
			t.Errorf("%s: expected invalid ID, got %v", op, err)
		}
	}
	_, err := r.Restore(ctx, RestoreSpec{SnapshotID: bad, CacheDir: cache, TargetDir: target}, nil)
	check("restore", err)
	_, err = r.ListSnapshotEntries(ctx, "", "", cache, bad, "/", 0, 10, true)
	check("ls", err)
	check("dump", r.StreamSnapshotFile(ctx, "", "", cache, bad, "/file", true, io.Discard))
	_, err = r.CopySnapshot(ctx, CopySpec{SourceSnapshotID: bad, CacheDir: cache, DstRepoPath: target, InitTargetIfEmpty: true})
	check("copy", err)
	_, err = r.ForgetAndPrune(ctx, ForgetSpec{SnapshotIDs: []string{"abcdef12", bad}, CacheDir: cache, RunPrune: true})
	check("forget", err)
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected side effects: %v, %v", entries, err)
	}
}

// Re-exec the test binary as a fake Restic so argv checks require no shell or repository.
func TestMain(m *testing.M) {
	if os.Getenv("DUOBEI_TEST_DAV") == "1" {
		fakeDAVCommand()
		return
	}
	if os.Getenv("DUOBEI_TEST_RESTIC") != "1" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	if slices.Contains(args, "snapshots") {
		// CopySnapshot lists the target before and after copying.
		if _, err := os.Stat(os.Getenv("DUOBEI_TEST_COPY_MARKER")); err == nil {
			fmt.Println(`[{"id":"abcdef12"}]`)
		} else {
			fmt.Println(`[]`)
		}
		return
	}
	var want []string
	if err := json.Unmarshal([]byte(os.Getenv("DUOBEI_TEST_ARGS")), &want); err != nil || !slices.Equal(args, want) {
		fmt.Fprintf(os.Stderr, "argv = %q, want %q", args, want)
		os.Exit(1)
	}
	switch {
	case slices.Contains(args, "cat"):
		fmt.Println(`{"id":"test-repo"}`)
	case slices.Contains(args, "copy"):
		if err := os.WriteFile(os.Getenv("DUOBEI_TEST_COPY_MARKER"), nil, 0o600); err != nil {
			panic(err)
		}
	case slices.Contains(args, "backup"):
		fmt.Fprintln(os.Stderr, "warning")
		fmt.Println(`{"message_type":"error","error":{"message":"unreadable test-password"}}`)
		os.Exit(3)
	}
}

func TestResticPositionalArguments(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r := &ResticEngine{Binary: bin}
	ctx := context.Background()
	root := t.TempDir()
	cache, target := filepath.Join(root, "cache"), filepath.Join(root, "target dir")
	t.Setenv("DUOBEI_TEST_RESTIC", "1")
	t.Setenv("DUOBEI_TEST_COPY_MARKER", filepath.Join(root, "copied"))
	expectArgs := func(args ...string) {
		b, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("DUOBEI_TEST_ARGS", string(b))
	}
	const id = "abcdef12"
	expectArgs("--no-lock", "--cache-dir", cache, "cat", "--", "config")
	if _, err := r.ProbeReadOnly(ctx, root, "", cache); err != nil {
		t.Fatal(err)
	}
	expectArgs("--cache-dir", cache, "backup", "--json", "--tag", "tag", "--exclude", "*.tmp", "--", "--verbose", "a b")
	res, err := r.Backup(ctx, BackupSpec{
		CacheDir: cache, Password: "test-password", Paths: []string{"--verbose", "a b"}, Tags: []string{"tag"}, Excludes: []string{"*.tmp"},
	}, nil)
	if err == nil || res == nil || res.ExitCode != 3 || !strings.Contains(res.SafeMessage, "unreadable [REDACTED]") {
		t.Fatalf("expected redacted structured backup error despite concurrent stderr, got %+v, %v", res, err)
	}
	expectArgs("--no-lock", "--cache-dir", cache, "restore", "--target", target, "--json", "--", id)
	if _, err := r.Restore(ctx, RestoreSpec{CacheDir: cache, TargetDir: target, ReadOnly: true, SnapshotID: id}, nil); err != nil {
		t.Fatal(err)
	}
	expectArgs("--no-lock", "--cache-dir", cache, "ls", "--json", "--", id, "/dir")
	if _, err := r.ListSnapshotEntries(ctx, root, "", cache, id, "dir", 0, 10, true); err != nil {
		t.Fatal(err)
	}
	expectArgs("--no-lock", "--cache-dir", cache, "ls", "--json", "--", id, "/")
	if _, err := r.ListSnapshotChildren(ctx, root, "", cache, id, "/", 0, 10, true); err != nil {
		t.Fatal(err)
	}
	expectArgs("--no-lock", "--cache-dir", cache, "dump", "--", id, "/file ")
	if err := r.StreamSnapshotFile(ctx, root, "", cache, id, "/file ", true, io.Discard); err != nil {
		t.Fatal(err)
	}
	expectArgs("--no-lock", "--cache-dir", cache, "dump", "--", id, "/file")
	if err := r.StreamSnapshotFile(ctx, root, "", cache, id, "file", true, io.Discard); err != nil {
		t.Fatal(err)
	}
	expectArgs("--cache-dir", cache, "copy", "--from-repo", root, "--", id)
	if _, err := r.CopySnapshot(ctx, CopySpec{CacheDir: cache, SrcRepoPath: root, DstRepoPath: target, SourceSnapshotID: id}); err != nil {
		t.Fatal(err)
	}
	expectArgs("--cache-dir", cache, "forget", "--", id, "01234567")
	if _, err := r.ForgetAndPrune(ctx, ForgetSpec{CacheDir: cache, SnapshotIDs: []string{id, "01234567"}}); err != nil {
		t.Fatal(err)
	}
}

func TestCopyRetryClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell Restic stand-in")
	}
	root := t.TempDir()
	r := ResticEngine{Binary: filepath.Join(root, "restic")}
	spec := CopySpec{CacheDir: root, SourceSnapshotID: "aaaaaaaa", Timeout: 100 * time.Millisecond}
	marker := r.Binary + ".copied"
	for _, tc := range []struct{ script, class string }{
		{`case " $* " in *" snapshots "*) echo 'permission denied' >&2; exit 1;; *) touch "$0.copied";; esac`, "pre_copy_list_failed"},
		{`case " $* " in *" snapshots "*) echo '[]';; *) exec sleep 5;; esac`, "timeout"},
		{`case " $* " in *" snapshots "*) echo '[]';; *) echo 'no space left on device' >&2; exit 11;; esac`, "disk_full"},
	} {
		if err := os.WriteFile(r.Binary, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		res, err := r.CopySnapshot(t.Context(), spec)
		if err == nil || res == nil || res.RetryClass != tc.class {
			t.Fatalf("want %s, got %+v, %v", tc.class, res, err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("copied despite failed target lookup")
		}
	}
}
