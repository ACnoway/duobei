package archive

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func extractTestTar(t *testing.T, target string, entries ...tar.Header) error {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		h.Mode = 0o755
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return safeExtractTar(&buf, target)
}

func TestSafeExtractTarRejectsUnsafeLinks(t *testing.T) {
	link := func(name, target string) tar.Header {
		return tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}
	}
	file := func(name string) tar.Header { return tar.Header{Typeflag: tar.TypeReg, Name: name} }
	for name, entries := range map[string][]tar.Header{
		"link-as-parent": {link("a/b/c", "../.."), link("a/b/c/d", "../../.."), file("a/b/c/d/file")},
		"indirect":       {link("a/b", ".."), link("a/c", "b/../outside")},
		"dangling":       {link("a", "missing")},
		"absolute":       {link("a", "/outside")},
		"replace-file":   {file("a"), link("a", ".")},
		"parent-escape":  {link("a", "../outside")},
		"windows-path":   {file(`..\file`)},
		"traversal":      {file("../file")},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "one", "two", "target")
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := extractTestTar(t, target, entries...); !errors.Is(err, ErrUnsafeArchivePath) {
				t.Fatalf("wanted unsafe path rejection, got %v", err)
			}
			for _, dir := range []string{root, filepath.Dir(target)} {
				if _, err := os.Lstat(filepath.Join(dir, "file")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected external file: %v", err)
				}
			}
		})
	}
}

func TestSafeExtractTarChecksExistingLinksAndPreservesForwardLink(t *testing.T) {
	target, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(target, "linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := extractTestTar(t, target, tar.Header{Typeflag: tar.TypeReg, Name: "linked/file"}); !errors.Is(err, ErrUnsafeArchivePath) {
		t.Fatalf("expected rejection of symlink parent, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected external write: %v", err)
	}
	target = t.TempDir()
	if err := extractTestTar(t, target,
		tar.Header{Typeflag: tar.TypeSymlink, Name: "dir/link", Linkname: "../file"},
		tar.Header{Typeflag: tar.TypeReg, Name: "file"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(target, "dir", "link")); err != nil || filepath.ToSlash(got) != "../file" {
		t.Fatalf("forward link: %q, %v", got, err)
	}
}

func writeSignedTestSet(t *testing.T, parts ...PartMeta) (string, ed25519.PublicKey) {
	t.Helper()
	src := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(Manifest{Schema: 1, SetID: "test", Parts: parts})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "manifest.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	if err := os.WriteFile(filepath.Join(src, "manifest.sig"), []byte(sig+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return src, pub
}

func TestSyncPartsResumableAuthenticatesAndValidatesBeforeWriting(t *testing.T) {
	part := PartMeta{Index: 1, Name: "part-000001", Bytes: 1, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("a")))}
	reject := func(src string, key ed25519.PublicKey, want error) {
		t.Helper()
		dst := filepath.Join(t.TempDir(), "dst")
		if _, err := SyncPartsResumable(src, dst, key); !errors.Is(err, want) {
			t.Fatalf("want %v, got %v", want, err)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected destination changes: %v", err)
		}
	}
	src, pub := writeSignedTestSet(t, part)
	reject(src, nil, ErrSignatureInvalid)
	reject(src, make(ed25519.PublicKey, ed25519.PublicKeySize), ErrSignatureInvalid)
	if err := os.WriteFile(filepath.Join(src, "manifest.json"), []byte("invalid JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	reject(src, pub, ErrSignatureInvalid)
	for _, name := range []string{"../file", `..\file`, "C:stream", "manifest.sig", "part-000001", ""} {
		bad := part
		bad.Index, bad.Name = 2, name
		src, pub := writeSignedTestSet(t, part, bad)
		reject(src, pub, ErrUnsafeArchivePath)
	}
}

func TestSyncPartsResumableRepairAndRejectLinkedDestination(t *testing.T) {
	data := []byte("data")
	part := PartMeta{Index: 1, Name: "part-000001", Bytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	src, pub := writeSignedTestSet(t, part)
	if err := os.WriteFile(filepath.Join(src, part.Name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	for i, want := range []int{1, 0, 1} {
		if i == 2 {
			if err := os.WriteFile(filepath.Join(dst, part.Name), []byte("oops"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		res, err := SyncPartsResumable(src, dst, pub)
		if err != nil || res.UploadedParts != want || res.SkippedParts != 1-want {
			t.Fatalf("sync %d: %+v, %v", i, res, err)
		}
	}
	t.Run("linked destination", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{part.Name, "manifest.json", "manifest.sig"} {
			dst := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dst, name)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if _, err := SyncPartsResumable(src, dst, pub); !errors.Is(err, ErrUnsafeArchivePath) {
				t.Fatalf("expected rejection of %s link, got %v", name, err)
			}
			if got, err := os.ReadFile(outside); err != nil || string(got) != "keep" {
				t.Fatalf("external file changed: %q, %v", got, err)
			}
		}
	})
}
