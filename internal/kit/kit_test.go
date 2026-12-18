package kit

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"testing"

	"golang.org/x/crypto/argon2"
)

func TestKitLegacyProfile(t *testing.T) {
	// Reproduce the pre-CLI V1 format without using the current encryptor.
	const pass = "legacy-kit-passphrase"
	plain, err := packTarGz(map[string][]byte{"batches_index.json": []byte(`[]`)})
	if err != nil {
		t.Fatal(err)
	}
	salt, nonce := []byte("0123456789abcdef"), []byte("0123456789ab")
	block, err := aes.NewCipher(argon2.IDKey([]byte(pass), salt, 3, 65536, 4, 32))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	ct := gcm.Seal(nil, nonce, plain, []byte("DUOBEI-KIT-V1"))
	legacy := map[string]any{
		"magic": "DUOBEI-KIT-V1", "algorithm": "AES-256-GCM", "kdf": "argon2id",
		"time": 3, "memory": 65536, "threads": 4, "exportedAt": "2026-01-01T00:00:00Z",
		"salt": base64.RawStdEncoding.EncodeToString(salt), "nonce": base64.RawStdEncoding.EncodeToString(nonce),
		"ciphertext": base64.StdEncoding.EncodeToString(ct),
	}
	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	files, err := DecryptRecoveryKit(raw, pass)
	if err != nil || string(files["batches_index.json"]) != "[]" {
		t.Fatalf("V1 read failed: %v", err)
	}
	for field, value := range map[string]any{"time": 0, "threads": 0, "memory": 4294967295, "nonce": "AA", "salt": "AA", "algorithm": "unknown", "kdf": "unknown", "magic": "unknown"} {
		old := legacy[field]
		legacy[field] = value
		invalid, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecryptArchive(invalid, []byte(pass)); err == nil {
			t.Fatalf("accepted invalid %s", field)
		}
		legacy[field] = old
	}
}

func TestKitRejectUnsafeArchive(t *testing.T) {
	for _, headers := range [][]tar.Header{
		{{Name: "../repo_credentials.json"}},
		{{Name: "repo_credentials.json", Typeflag: tar.TypeSymlink, Linkname: "other"}},
		{{Name: "endpoint.json"}, {Name: "endpoint.json"}},
		{{Name: "endpoint.json", Size: maxBundleBytes}},
	} {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		for _, hdr := range headers {
			if err := tw.WriteHeader(&hdr); err != nil {
				t.Fatal(err)
			}
		}
		_ = tw.Close() // The oversize test deliberately omits the declared payload.
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := unpackTarGz(buf.Bytes()); err == nil {
			t.Fatal("accepted unsafe archive entry")
		}
	}
}
