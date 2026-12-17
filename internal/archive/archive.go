package archive

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
)

const (
	FormatTarZst    = "tar_zst"
	FormatTarZstAge = "tar_zst_age"
	FormatResticTar = "restic_tar"

	maxManifestBytes = 8 << 20 // 8 MiB
	maxPartCount     = 100000
)

var (
	ErrPlaintextNotAllowed = errors.New("plaintext tar_zst format requires explicit opt-in")
	ErrSignatureInvalid    = errors.New("archive manifest Ed25519 signature verification failed")
	ErrPartMissingOrCorrupt = errors.New("archive part is missing or failed SHA-256 verification")
	ErrUnsafeArchivePath   = errors.New("archive contains unsafe path or symlink escape")
)

type PartMeta struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Schema           int        `json:"schema"`
	SetID            string     `json:"setId"`
	BatchID          string     `json:"batchId"`
	CapturedAt       string     `json:"capturedAt"`
	Format           string     `json:"format"`
	SourceSnapshotID string     `json:"sourceSnapshotId"`
	TargetSnapshotID string     `json:"targetSnapshotId,omitempty"`
	RecipientID      string     `json:"recipientId,omitempty"`
	SignerID         string     `json:"signerId"`
	Parts            []PartMeta `json:"parts"`
}

type BuildSpec struct {
	SetID              string
	BatchID            string
	CapturedAt         time.Time
	Format             string // tar_zst, tar_zst_age, restic_tar
	AllowPlaintext     bool
	SrcRepoPath        string
	SrcRepoPassword    string
	SourceSnapshotID   string
	OutputSetDir       string
	WorkDir            string
	MaxPartBytes       int64
	AgeRecipientPubKey string // required for tar_zst_age
	RecipientID        string
	TargetRepoPassword string // required for restic_tar
	SignerID           string
	SigningPrivKey     ed25519.PrivateKey
}

type BuildResult struct {
	Manifest     Manifest `json:"manifest"`
	ManifestPath string   `json:"manifestPath"`
	SigPath      string   `json:"sigPath"`
	TotalBytes   int64    `json:"totalBytes"`
}

type SyncResult struct {
	UploadedParts int `json:"uploadedParts"`
	SkippedParts  int `json:"skippedParts"`
	TotalParts    int `json:"totalParts"`
}

type RestoreSpec struct {
	SetDir             string
	TargetDir          string
	WorkDir            string
	TrustedPublicKey   ed25519.PublicKey
	AgePrivateKey      string // for tar_zst_age
	ResticRepoPassword string // for restic_tar
}

// BuildSignedArchiveSet generates an offline archive in one of the three v0.1 formats from a fixed snapshot ID,
// splits it into ordered SHA-256 parts, and writes manifest.json + Ed25519 manifest.sig.
func BuildSignedArchiveSet(ctx context.Context, resticEng *engine.ResticEngine, spec BuildSpec) (*BuildResult, error) {
	if strings.TrimSpace(spec.SourceSnapshotID) == "" || strings.EqualFold(spec.SourceSnapshotID, "latest") {
		return nil, errors.New("explicit sourceSnapshotId is required")
	}
	if len(spec.SigningPrivKey) != ed25519.PrivateKeySize {
		return nil, errors.New("valid Ed25519 signing private key is required")
	}
	if spec.Format == FormatTarZst && !spec.AllowPlaintext {
		return nil, ErrPlaintextNotAllowed
	}
	if spec.MaxPartBytes <= 0 {
		spec.MaxPartBytes = 64 << 20
	}
	if err := os.MkdirAll(spec.OutputSetDir, 0o750); err != nil {
		return nil, err
	}
	if spec.WorkDir == "" {
		spec.WorkDir = os.TempDir()
	}
	stageDir, err := os.MkdirTemp(spec.WorkDir, "duobei-arch-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)

	var (
		sourceTreeDir    string
		targetSnapshotID string
	)
	cacheDir := filepath.Join(stageDir, "cache")

	switch spec.Format {
	case FormatTarZst, FormatTarZstAge:
		sourceTreeDir = filepath.Join(stageDir, "tree")
		if _, err := resticEng.Restore(ctx, engine.RestoreSpec{
			RepoPath:   spec.SrcRepoPath,
			Password:   spec.SrcRepoPassword,
			CacheDir:   cacheDir,
			SnapshotID: spec.SourceSnapshotID,
			TargetDir:  sourceTreeDir,
			ReadOnly:   true,
		}, nil); err != nil {
			return nil, fmt.Errorf("export source snapshot tree: %w", err)
		}

	case FormatResticTar:
		if spec.TargetRepoPassword == "" {
			return nil, errors.New("targetRepoPassword is required for restic_tar format")
		}
		sourceTreeDir = filepath.Join(stageDir, "isolated-repo")
		cpRes, err := resticEng.CopySnapshot(ctx, engine.CopySpec{
			SrcRepoPath:       spec.SrcRepoPath,
			SrcPassword:       spec.SrcRepoPassword,
			DstRepoPath:       sourceTreeDir,
			DstPassword:       spec.TargetRepoPassword,
			CacheDir:          cacheDir,
			SourceSnapshotID:  spec.SourceSnapshotID,
			InitTargetIfEmpty: true,
		})
		if err != nil {
			return nil, fmt.Errorf("build isolated restic_tar repo: %w", err)
		}
		targetSnapshotID = cpRes.TargetSnapshotID

	default:
		return nil, fmt.Errorf("unsupported archive format %q", spec.Format)
	}

	// Stream archive directly into split part writer
	splitter := newPartSplitter(spec.OutputSetDir, spec.MaxPartBytes)

	var streamErr error
	switch spec.Format {
	case FormatTarZst:
		zw, err := zstd.NewWriter(splitter)
		if err != nil {
			return nil, err
		}
		streamErr = writeDeterministicTar(sourceTreeDir, zw)
		if closeErr := zw.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}

	case FormatTarZstAge:
		recipient, err := age.ParseX25519Recipient(strings.TrimSpace(spec.AgeRecipientPubKey))
		if err != nil {
			return nil, fmt.Errorf("invalid age recipient public key: %w", err)
		}
		aw, err := age.Encrypt(splitter, recipient)
		if err != nil {
			return nil, err
		}
		zw, err := zstd.NewWriter(aw)
		if err != nil {
			return nil, err
		}
		streamErr = writeDeterministicTar(sourceTreeDir, zw)
		if closeErr := zw.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}
		if closeErr := aw.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}

	case FormatResticTar:
		streamErr = writeDeterministicTar(sourceTreeDir, splitter)
	}

	if closeErr := splitter.Close(); closeErr != nil && streamErr == nil {
		streamErr = closeErr
	}
	if streamErr != nil {
		return nil, streamErr
	}

	capturedAt := spec.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	}
	manifest := Manifest{
		Schema:           1,
		SetID:            spec.SetID,
		BatchID:          spec.BatchID,
		CapturedAt:       capturedAt.UTC().Format(time.RFC3339),
		Format:           spec.Format,
		SourceSnapshotID: spec.SourceSnapshotID,
		TargetSnapshotID: targetSnapshotID,
		RecipientID:      spec.RecipientID,
		SignerID:         spec.SignerID,
		Parts:            splitter.parts,
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(spec.SigningPrivKey, manifestBytes)

	manifestPath := filepath.Join(spec.OutputSetDir, "manifest.json")
	sigPath := filepath.Join(spec.OutputSetDir, "manifest.sig")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o640); err != nil {
		return nil, err
	}
	if err := os.WriteFile(sigPath, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o640); err != nil {
		return nil, err
	}

	var totalBytes int64
	for _, p := range manifest.Parts {
		totalBytes += p.Bytes
	}
	return &BuildResult{
		Manifest:     manifest,
		ManifestPath: manifestPath,
		SigPath:      sigPath,
		TotalBytes:   totalBytes,
	}, nil
}

// SyncPartsResumable copies ONLY missing or SHA-256-mismatched parts for the SAME setId to dstSetDir,
// verifies every part on readback, and writes manifest.json + manifest.sig LAST as completion marker.
func SyncPartsResumable(srcSetDir, dstSetDir string) (*SyncResult, error) {
	if err := os.MkdirAll(dstSetDir, 0o750); err != nil {
		return nil, err
	}
	rawManifest, err := os.ReadFile(filepath.Join(srcSetDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	rawSig, err := os.ReadFile(filepath.Join(srcSetDir, "manifest.sig"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(rawManifest, &m); err != nil {
		return nil, err
	}

	res := &SyncResult{TotalParts: len(m.Parts)}
	for _, p := range m.Parts {
		dstPart := filepath.Join(dstSetDir, p.Name)
		if ok, _ := verifyFileHash(dstPart, p.Bytes, p.SHA256); ok {
			res.SkippedParts++
			continue
		}
		srcPart := filepath.Join(srcSetDir, p.Name)
		if err := copyFile(srcPart, dstPart); err != nil {
			return nil, fmt.Errorf("upload part %s: %w", p.Name, err)
		}
		if ok, _ := verifyFileHash(dstPart, p.Bytes, p.SHA256); !ok {
			return nil, fmt.Errorf("%w: readback mismatch on %s", ErrPartMissingOrCorrupt, p.Name)
		}
		res.UploadedParts++
	}

	// Write manifest and signature LAST after all parts pass readback verification.
	if err := os.WriteFile(filepath.Join(dstSetDir, "manifest.json"), rawManifest, 0o640); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dstSetDir, "manifest.sig"), rawSig, 0o640); err != nil {
		return nil, err
	}
	return res, nil
}

// VerifyAndRestoreArchive independently verifies Ed25519 signature + all part SHA-256 digests,
// reassembles the stream, decrypts (if encrypted), and safely extracts into an empty directory.
// Requires ZERO access to panel DB, A, or B!
func VerifyAndRestoreArchive(ctx context.Context, resticEng *engine.ResticEngine, spec RestoreSpec) (*Manifest, error) {
	if len(spec.TrustedPublicKey) != ed25519.PublicKeySize {
		return nil, errors.New("trusted Ed25519 public key is required")
	}
	if err := agent.CheckEmptyDir(spec.TargetDir); err != nil {
		return nil, err
	}

	manifestPath := filepath.Join(spec.SetDir, "manifest.json")
	sigPath := filepath.Join(spec.SetDir, "manifest.sig")

	st, err := os.Stat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("manifest missing: %w", err)
	}
	if st.Size() > maxManifestBytes {
		return nil, errors.New("manifest exceeds size limit")
	}
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	sigRaw, err := os.ReadFile(sigPath)
	if err != nil {
		return nil, fmt.Errorf("manifest signature missing: %w", err)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigRaw)))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, ErrSignatureInvalid
	}
	if !ed25519.Verify(spec.TrustedPublicKey, manifestBytes, sigBytes) {
		return nil, ErrSignatureInvalid
	}

	var m Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if len(m.Parts) == 0 || len(m.Parts) > maxPartCount {
		return nil, errors.New("invalid archive part count")
	}

	// Verify sequential ordinals, safe single-segment filenames, and exact byte size + SHA-256 for every part.
	partPaths := make([]string, len(m.Parts))
	for i, p := range m.Parts {
		if p.Index != i+1 {
			return nil, fmt.Errorf("%w: non-sequential part index %d (expected %d)", ErrPartMissingOrCorrupt, p.Index, i+1)
		}
		if p.Name == "" || strings.ContainsAny(p.Name, `/\`) || p.Name == "." || p.Name == ".." {
			return nil, fmt.Errorf("%w: invalid part filename %q", ErrUnsafeArchivePath, p.Name)
		}
		full := filepath.Join(spec.SetDir, p.Name)
		ok, err := verifyFileHash(full, p.Bytes, p.SHA256)
		if err != nil || !ok {
			return nil, fmt.Errorf("%w: %s", ErrPartMissingOrCorrupt, p.Name)
		}
		partPaths[i] = full
	}

	// Open ordered multi-part reader
	pr := &multiPartReader{paths: partPaths}
	defer pr.Close()

	if err := os.MkdirAll(spec.TargetDir, 0o750); err != nil {
		return nil, err
	}

	switch m.Format {
	case FormatTarZst:
		zr, err := zstd.NewReader(pr)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		if err := safeExtractTar(zr, spec.TargetDir); err != nil {
			return nil, err
		}

	case FormatTarZstAge:
		ident, err := age.ParseX25519Identity(strings.TrimSpace(spec.AgePrivateKey))
		if err != nil {
			return nil, fmt.Errorf("invalid age identity private key: %w", err)
		}
		ar, err := age.Decrypt(pr, ident)
		if err != nil {
			return nil, fmt.Errorf("age decrypt failed: %w", err)
		}
		zr, err := zstd.NewReader(ar)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		if err := safeExtractTar(zr, spec.TargetDir); err != nil {
			return nil, err
		}

	case FormatResticTar:
		if spec.ResticRepoPassword == "" {
			return nil, errors.New("resticRepoPassword required to restore restic_tar archive")
		}
		workBase := spec.WorkDir
		if workBase == "" {
			workBase = os.TempDir()
		}
		tmpRepo, err := os.MkdirTemp(workBase, "duobei-restic-tar-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmpRepo)
		repoDir := filepath.Join(tmpRepo, "repo")
		cacheDir := filepath.Join(tmpRepo, "cache")
		if err := os.MkdirAll(repoDir, 0o750); err != nil {
			return nil, err
		}
		if err := safeExtractTar(pr, repoDir); err != nil {
			return nil, err
		}
		// Verify extracted Restic repository data integrity before restoring!
		if _, err := resticEng.CheckRepo(ctx, repoDir, spec.ResticRepoPassword, cacheDir, true); err != nil {
			return nil, fmt.Errorf("restic_tar repository integrity check failed: %w", err)
		}
		snapID := m.TargetSnapshotID
		if snapID == "" {
			snapID = m.SourceSnapshotID
		}
		if _, err := resticEng.Restore(ctx, engine.RestoreSpec{
			RepoPath:   repoDir,
			Password:   spec.ResticRepoPassword,
			CacheDir:   cacheDir,
			SnapshotID: snapID,
			TargetDir:  spec.TargetDir,
			ReadOnly:   true,
		}, nil); err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("unsupported archive format %q", m.Format)
	}

	return &m, nil
}

// --- Internal helpers ---

type partSplitter struct {
	dir          string
	maxPartBytes int64
	parts        []PartMeta
	curFile      *os.File
	curHash      io.Writer
	curHasher    interface{ Sum([]byte) []byte }
	curWritten   int64
	curIndex     int
	curName      string
}

func newPartSplitter(dir string, maxPartBytes int64) *partSplitter {
	return &partSplitter{dir: dir, maxPartBytes: maxPartBytes}
}

func (ps *partSplitter) openNext() error {
	if err := ps.finishCurrent(); err != nil {
		return err
	}
	ps.curIndex++
	ps.curName = fmt.Sprintf("part-%06d", ps.curIndex)
	f, err := os.OpenFile(filepath.Join(ps.dir, ps.curName), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	h := sha256.New()
	ps.curFile = f
	ps.curHasher = h
	ps.curHash = io.MultiWriter(f, h)
	ps.curWritten = 0
	return nil
}

func (ps *partSplitter) finishCurrent() error {
	if ps.curFile == nil {
		return nil
	}
	err := ps.curFile.Close()
	ps.curFile = nil
	if err != nil {
		return err
	}
	ps.parts = append(ps.parts, PartMeta{
		Index:  ps.curIndex,
		Name:   ps.curName,
		Bytes:  ps.curWritten,
		SHA256: hex.EncodeToString(ps.curHasher.Sum(nil)),
	})
	return nil
}

func (ps *partSplitter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		if ps.curFile == nil || ps.curWritten >= ps.maxPartBytes {
			if err := ps.openNext(); err != nil {
				return total, err
			}
		}
		avail := ps.maxPartBytes - ps.curWritten
		chunk := p
		if int64(len(chunk)) > avail {
			chunk = p[:avail]
		}
		n, err := ps.curHash.Write(chunk)
		ps.curWritten += int64(n)
		total += n
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

func (ps *partSplitter) Close() error {
	return ps.finishCurrent()
}

type multiPartReader struct {
	paths []string
	idx   int
	cur   *os.File
}

func (m *multiPartReader) Read(p []byte) (int, error) {
	for {
		if m.cur == nil {
			if m.idx >= len(m.paths) {
				return 0, io.EOF
			}
			f, err := os.Open(m.paths[m.idx])
			if err != nil {
				return 0, err
			}
			m.cur = f
			m.idx++
		}
		n, err := m.cur.Read(p)
		if err == io.EOF {
			_ = m.cur.Close()
			m.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (m *multiPartReader) Close() error {
	if m.cur != nil {
		err := m.cur.Close()
		m.cur = nil
		return err
	}
	return nil
}

func writeDeterministicTar(rootDir string, w io.Writer) error {
	tw := tar.NewWriter(w)
	defer tw.Close()

	var relPaths []string
	err := filepath.Walk(rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil || rel == "." {
			return err
		}
		relPaths = append(relPaths, rel)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(relPaths)

	for _, rel := range relPaths {
		full := filepath.Join(rootDir, rel)
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		var linkTarget string
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err = os.Readlink(full)
			if err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(full)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			_ = f.Close()
			if copyErr != nil {
				return copyErr
			}
		}
	}
	return tw.Close()
}

func safeExtractTar(r io.Reader, targetDir string) error {
	tr := tar.NewReader(bufio.NewReader(r))
	canonTarget, err := agent.CanonicalPath(targetDir)
	if err != nil {
		return err
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if filepath.IsAbs(name) || strings.HasPrefix(name, "..") {
			return fmt.Errorf("%w: %s", ErrUnsafeArchivePath, hdr.Name)
		}
		dest := filepath.Join(canonTarget, name)
		if !agent.IsWithin(dest, canonTarget) {
			return fmt.Errorf("%w: %s", ErrUnsafeArchivePath, hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dest, 0o750); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
				return err
			}
			// Strip execute bits by default per docs/05-engines.md safety rule
			mode := os.FileMode(hdr.Mode) & 0o666
			if mode == 0 {
				mode = 0o640
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink:
			linkTarget := hdr.Linkname
			if filepath.IsAbs(linkTarget) {
				return fmt.Errorf("%w: absolute symlink %s -> %s", ErrUnsafeArchivePath, hdr.Name, linkTarget)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(dest), linkTarget))
			if !agent.IsWithin(resolved, canonTarget) {
				return fmt.Errorf("%w: symlink escape %s -> %s", ErrUnsafeArchivePath, hdr.Name, linkTarget)
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
				return err
			}
			_ = os.Remove(dest)
			_ = os.Symlink(linkTarget, dest)
		default:
			// Reject special devices (char/block/fifo)
			return fmt.Errorf("%w: unsupported tar entry type %d (%s)", ErrUnsafeArchivePath, hdr.Typeflag, hdr.Name)
		}
	}
}

func verifyFileHash(path string, expectedBytes int64, expectedSHA string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if info.Size() != expectedBytes {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == expectedSHA, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
