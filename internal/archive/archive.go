package archive

import (
	"archive/tar"
	"bufio"
	"bytes"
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
	ErrPlaintextNotAllowed  = errors.New("plaintext tar_zst format requires explicit opt-in")
	ErrSignatureInvalid     = errors.New("archive manifest Ed25519 signature verification failed")
	ErrPartMissingOrCorrupt = errors.New("archive part is missing or failed SHA-256 verification")
	ErrUnsafeArchivePath    = errors.New("archive contains unsafe path or symlink escape")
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

// Grant only the private temporary repository of this archive operation.
// The source still uses the normal policy, and the shared engine is unchanged.
func withStagingRepo(r *engine.ResticEngine, path string) *engine.ResticEngine {
	if r.CheckLocalRepo == nil {
		return r
	}
	local := *r
	local.CheckLocalRepo = func(repo string) error {
		if repo == path {
			return nil
		}
		return r.CheckLocalRepo(repo)
	}
	return &local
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
		cpRes, err := withStagingRepo(resticEng, sourceTreeDir).CopySnapshot(ctx, engine.CopySpec{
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

// SyncPartsResumable authenticates the source with an independently trusted key,
// copies only missing or corrupt parts, then publishes the signed manifest last.
func SyncPartsResumable(srcSetDir, dstSetDir string, trustedPubKey ed25519.PublicKey) (*SyncResult, error) {
	src, err := os.OpenRoot(srcSetDir)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	var m Manifest
	rawManifest, rawSig, err := readSignedManifest(src, trustedPubKey, &m)
	if err != nil {
		return nil, err
	}
	if err := validateParts(m.Parts); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dstSetDir, 0o750); err != nil {
		return nil, err
	}
	dst, err := os.OpenRoot(dstSetDir)
	if err != nil {
		return nil, err
	}
	defer dst.Close()

	res := &SyncResult{TotalParts: len(m.Parts)}
	for _, p := range m.Parts {
		if ok, err := verifyFileHash(dst, p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		} else if ok {
			res.SkippedParts++
			continue
		}
		if err := copyPart(src, dst, p); err != nil {
			return nil, fmt.Errorf("upload part %s: %w", p.Name, err)
		}
		if ok, _ := verifyFileHash(dst, p); !ok {
			return nil, fmt.Errorf("%w: readback mismatch on %s", ErrPartMissingOrCorrupt, p.Name)
		}
		res.UploadedParts++
	}

	// Write manifest and signature LAST after all parts pass readback verification.
	if err := replaceRegularFile(dst, "manifest.json", bytes.NewReader(rawManifest)); err != nil {
		return nil, err
	}
	if err := replaceRegularFile(dst, "manifest.sig", bytes.NewReader(rawSig)); err != nil {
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

	set, err := os.OpenRoot(spec.SetDir)
	if err != nil {
		return nil, err
	}
	defer set.Close()
	var m Manifest
	if _, _, err := readSignedManifest(set, spec.TrustedPublicKey, &m); err != nil {
		return nil, err
	}
	if err := validateParts(m.Parts); err != nil {
		return nil, err
	}
	for _, p := range m.Parts {
		ok, err := verifyFileHash(set, p)
		if err != nil || !ok {
			return nil, fmt.Errorf("%w: %s", ErrPartMissingOrCorrupt, p.Name)
		}
	}

	// Open ordered multi-part reader
	pr := &multiPartReader{root: set, parts: m.Parts}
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
		resticEng = withStagingRepo(resticEng, repoDir)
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
	root  *os.Root
	parts []PartMeta
	idx   int
	cur   *os.File
}

func (m *multiPartReader) Read(p []byte) (int, error) {
	for {
		if m.cur == nil {
			if m.idx >= len(m.parts) {
				return 0, io.EOF
			}
			f, err := openRegularFile(m.root, m.parts[m.idx].Name)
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
	root, err := os.OpenRoot(targetDir)
	if err != nil {
		return err
	}
	defer root.Close()
	type link struct{ name, target string }
	var links []link
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if errors.Is(err, tar.ErrInsecurePath) {
			return fmt.Errorf("%w: %v", ErrUnsafeArchivePath, err)
		}
		if err != nil {
			return err
		}
		if !filepath.IsLocal(hdr.Name) || strings.ContainsAny(hdr.Name, `\:`) {
			return fmt.Errorf("%w: %s", ErrUnsafeArchivePath, hdr.Name)
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := mkdirArchiveDir(root, name); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := mkdirArchiveDir(root, filepath.Dir(name)); err != nil {
				return err
			}
			// Strip execute bits by default per docs/05-engines.md safety rule
			mode := os.FileMode(hdr.Mode) & 0o666
			if mode == 0 {
				mode = 0o640
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%w: conflicting entry %s", ErrUnsafeArchivePath, name)
			}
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
			if err := mkdirArchiveDir(root, filepath.Dir(name)); err != nil {
				return err
			}
			links = append(links, link{name, filepath.FromSlash(hdr.Linkname)})
		default:
			// Reject special devices (char/block/fifo)
			return fmt.Errorf("%w: unsupported tar entry type %d (%s)", ErrUnsafeArchivePath, hdr.Typeflag, hdr.Name)
		}
	}
	// Resolve every target against the link-free tree, including forward references.
	// A link cannot replace an existing entry or serve as another entry's parent.
	for _, l := range links {
		if _, err := root.Lstat(l.name); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: conflicting symlink %s", ErrUnsafeArchivePath, l.name)
		}
		if err := checkArchiveLink(root, l.name, l.target); err != nil {
			return err
		}
	}
	for _, l := range links {
		if err := createArchiveLink(root, l.target, l.name); err != nil {
			return fmt.Errorf("create symlink %s: %w", l.name, err)
		}
	}
	return nil
}

// Go 1.24 has Root.Mkdir but not Root.MkdirAll. Never descend through a link.
func mkdirArchiveDir(root *os.Root, dir string) error {
	cur := "."
	for _, part := range strings.Split(dir, string(os.PathSeparator)) {
		cur = filepath.Join(cur, part)
		st, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(cur, 0o750); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: invalid directory %s", ErrUnsafeArchivePath, cur)
		}
	}
	return nil
}

func checkArchiveLink(root *os.Root, name, target string) error {
	if target == "" || strings.HasPrefix(filepath.ToSlash(target), "/") || strings.ContainsAny(filepath.ToSlash(target), `\:`) {
		return fmt.Errorf("%w: invalid symlink %s -> %s", ErrUnsafeArchivePath, name, target)
	}
	// Do not clean away a potentially linked component before checking it.
	cur := filepath.Dir(name)
	parts := strings.Split(target, string(os.PathSeparator))
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		if !filepath.IsLocal(cur) {
			return fmt.Errorf("%w: symlink escape %s -> %s", ErrUnsafeArchivePath, name, target)
		}
		st, err := root.Lstat(cur)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || (!st.IsDir() && (i != len(parts)-1 || !st.Mode().IsRegular())) {
			return fmt.Errorf("%w: invalid symlink target %s -> %s", ErrUnsafeArchivePath, name, target)
		}
	}
	return nil
}

func verifyFileHash(root *os.Root, part PartMeta) (bool, error) {
	f, err := openRegularFile(root, part.Name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() != part.Bytes {
		return false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == part.SHA256, nil
}

func copyPart(src, dst *os.Root, p PartMeta) error {
	in, err := openRegularFile(src, p.Name)
	if err != nil {
		return err
	}
	defer in.Close()
	if st, err := in.Stat(); err != nil || st.Size() != p.Bytes {
		return ErrPartMissingOrCorrupt
	}
	return replaceRegularFile(dst, p.Name, io.LimitReader(in, p.Bytes))
}

// Unlink before creating exclusively: never truncate through a symlink or hard link.
func replaceRegularFile(dst *os.Root, name string, in io.Reader) error {
	if st, err := dst.Lstat(name); err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%w: invalid destination %s", ErrUnsafeArchivePath, name)
		}
		if err := dst.Remove(name); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := dst.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
