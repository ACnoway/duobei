package engine

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRestrictedSSHPathPolicy(t *testing.T) {
	for _, raw := range []string{
		"", "/", "relative", "/srv/../srv/site", "/srv/./site", "/srv/site/..",
		" /srv/site", "/srv/site ", "/srv/site\n", "/srv/\tfile", "/srv/\u00a0file",
		"/srv/a b", "/srv/a\x00b", "/srv/a\x7fb", "/srv/a*", "/srv/?", "/srv/[ab]",
		"/srv/-file", "/srv/--option/site", "/srv/a'b", "/srv/a;b", "/srv/$(name)",
	} {
		if _, err := ValidateRestrictedSSHPath([]string{"/srv"}, raw); err == nil {
			t.Errorf("accepted unsafe path %q", raw)
		}
		if cmd, err := BuildPinnedTarCommand(raw); err == nil || cmd != "" {
			t.Errorf("direct builder accepted %q: %q, %v", raw, cmd, err)
		}
	}
	if _, err := ValidateRestrictedSSHPath([]string{"/srv/site", "/x/../srv", "/srv "}, "/srv/site2"); !errors.Is(err, ErrSSHPathNotAllowed) {
		t.Fatalf("sibling prefix or invalid stored root allowed: %v", err)
	}
	p, err := ValidateRestrictedSSHPath([]string{"/srv/site/"}, "/srv/site//数据-1.2/")
	if err != nil || p != "/srv/site/数据-1.2" {
		t.Fatalf("valid child: %q, %v", p, err)
	}
	cmd, err := BuildPinnedTarCommand(p)
	if err != nil || cmd != "tar -cf - -C '/srv/site' -- '数据-1.2'" {
		t.Fatalf("pinned command: %q, %v", cmd, err)
	}
}

func sshTestTar(t *testing.T, headers ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, hdr := range headers {
		if err := w.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := w.Write(bytes.Repeat([]byte("x"), int(hdr.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestRestrictedSSHTarLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries int
		bytes   int64
		wantErr error
	}{
		{"exact", 3, 5, nil},
		{"cumulative bytes", 3, 4, ErrSSHArchiveLimit},
		{"entries including directory", 2, 5, ErrSSHArchiveLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "new", "capture")
			stream := sshTestTar(t, tar.Header{Name: "site/", Typeflag: tar.TypeDir},
				tar.Header{Name: "site/a", Size: 3}, tar.Header{Name: "site/b", Size: 2})
			count, size, hash, err := extractSSHTar(stream, dest, tc.entries, tc.bytes)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("extract: %v, want %v", err, tc.wantErr)
			}
			data, readErr := os.ReadFile(filepath.Join(dest, "site", "b"))
			if tc.wantErr != nil {
				if !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("over-limit file was created: %v", readErr)
				}
			} else if count != 2 || size != 5 || len(hash) != 64 || readErr != nil || string(data) != "xx" {
				t.Fatalf("extracted %d files, %d bytes, hash=%q, last=%q, err=%v", count, size, hash, data, readErr)
			}
		})
	}
}

func TestRestrictedSSHTarRejectsUnsafeEntries(t *testing.T) {
	for _, hdr := range []tar.Header{
		{Name: "../outside"}, {Name: "site/../outside"}, {Name: "/absolute"},
		{Name: `..\outside`}, {Name: "C:/outside"},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "other"},
		{Name: "link", Typeflag: tar.TypeLink, Linkname: "other"},
		{Name: "special", Typeflag: tar.TypeFifo}, {Name: "unknown", Typeflag: 'Z'},
	} {
		if _, _, _, err := safeExtractSSHTarStream(sshTestTar(t, hdr), t.TempDir()); err == nil {
			t.Errorf("accepted unsafe entry: %+v", hdr)
		}
	}
}

func TestRestrictedSSHTarNeverOverwrites(t *testing.T) {
	dest := t.TempDir()
	first := tar.Header{Name: "site/file", Size: 3}
	second := tar.Header{Name: "site/file", Size: 1}
	if _, _, _, err := safeExtractSSHTarStream(sshTestTar(t, first, second), dest); err == nil {
		t.Fatal("duplicate file accepted")
	}
	if _, _, _, err := safeExtractSSHTarStream(sshTestTar(t, tar.Header{Name: "new"}), dest); !errors.Is(err, ErrSSHUnsafeArchivePath) {
		t.Fatalf("non-empty destination: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "site", "file"))
	if err != nil || string(data) != "xxx" {
		t.Fatalf("original contents changed: %q, %v", data, err)
	}
}

func TestRestrictedSSHTarRejectsLinkedDestination(t *testing.T) {
	outside := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}
	stream := sshTestTar(t, tar.Header{Name: "site/file", Size: 1})
	if _, _, _, err := safeExtractSSHTarStream(stream, filepath.Join(link, "capture")); err == nil {
		t.Fatal("accepted linked parent")
	}
	if _, err := os.Stat(filepath.Join(outside, "capture")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected destination through linked parent: %v", err)
	}
}
