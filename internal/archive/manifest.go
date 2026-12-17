package archive

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

func openRegularFile(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: expected regular file %s", ErrUnsafeArchivePath, name)
	}
	return root.Open(name)
}

func readBounded(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := openRegularFile(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds size limit", name)
	}
	return data, err
}

// Verify the exact bytes before parsing, and return those same bytes for sync.
func readSignedManifest(root *os.Root, key ed25519.PublicKey, dest any) ([]byte, []byte, error) {
	if len(key) != ed25519.PublicKeySize {
		return nil, nil, fmt.Errorf("%w: trusted Ed25519 public key is required", ErrSignatureInvalid)
	}
	raw, err := readBounded(root, "manifest.json", maxManifestBytes)
	if err != nil {
		return nil, nil, err
	}
	rawSig, err := readBounded(root, "manifest.sig", 1024)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrSignatureInvalid, err)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawSig)))
	if err != nil || !ed25519.Verify(key, raw, sig) {
		return nil, nil, ErrSignatureInvalid
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return nil, nil, fmt.Errorf("parse manifest: %w", err)
	}
	return raw, rawSig, nil
}

func validateParts(parts []PartMeta) error {
	if len(parts) == 0 || len(parts) > maxPartCount {
		return fmt.Errorf("%w: invalid archive part count", ErrPartMissingOrCorrupt)
	}
	for i, p := range parts {
		if p.Index != i+1 {
			return fmt.Errorf("%w: non-sequential part index %d (expected %d)", ErrPartMissingOrCorrupt, p.Index, i+1)
		}
		// Match the writer's canonical name, excluding aliases, duplicates and metadata files.
		if p.Name != fmt.Sprintf("part-%06d", p.Index) {
			return fmt.Errorf("%w: invalid part filename %q", ErrUnsafeArchivePath, p.Name)
		}
		digest, err := hex.DecodeString(p.SHA256)
		if p.Bytes <= 0 || err != nil || len(digest) != sha256.Size {
			return fmt.Errorf("%w: invalid metadata for %s", ErrPartMissingOrCorrupt, p.Name)
		}
	}
	return nil
}
