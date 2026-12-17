package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/ssh"
)

var (
	ErrSSHHostKeyChanged    = errors.New("SSH host key fingerprint mismatch; source paused for security")
	ErrSSHPathNotAllowed    = errors.New("requested SSH capture path is outside allowed paths")
	ErrSSHArbitraryShell    = errors.New("arbitrary remote shell execution is forbidden on restricted SSH sources")
	ErrSSHSourceOffline     = errors.New("restricted SSH source is unreachable or offline")
	ErrSSHUnsafeArchivePath = errors.New("SSH capture stream contained unsafe archive path")
	ErrSSHArchiveLimit      = errors.New("SSH capture archive exceeds extraction limits")
)

const (
	maxSSHArchiveEntries = 100_000
	maxSSHArchiveBytes   = 10 << 30 // 10 GiB of uncompressed file data
)

type RestrictedSSHSpec struct {
	Host               string
	Port               int
	Username           string
	PrivateKeyPEM      []byte // optional: key auth
	Password           string // optional: password auth (testing/fallback)
	HostKeyFingerprint string // required: exact SHA256:... fingerprint from ssh.FingerprintSHA256
	AllowedPaths       []string
	RequestedPath      string
	DestDir            string
	Timeout            time.Duration
}

type RestrictedSSHResult struct {
	Host            string `json:"host"`
	Port            int    `json:"port"`
	VerifiedHostKey string `json:"verifiedHostKey"`
	CapturedPath    string `json:"capturedPath"`
	DestDir         string `json:"destDir"`
	FixedCommand    string `json:"fixedCommand"`
	ExtractedFiles  int    `json:"extractedFiles"`
	TotalBytes      int64  `json:"totalBytes"`
	TreeSHA256      string `json:"treeSha256"`
	DurationMs      int64  `json:"durationMs"`
}

// Validate raw arguments before cleaning: never trim whitespace or resolve a
// traversal component into an otherwise allowed path.
func cleanSSHPath(raw string) (string, error) {
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: path must be absolute POSIX path", ErrSSHPathNotAllowed)
	}
	for part := range strings.SplitSeq(raw, "/") {
		if part == "." || part == ".." {
			return "", ErrSSHPathNotAllowed
		}
		if strings.HasPrefix(part, "-") {
			return "", ErrSSHArbitraryShell
		}
		for _, r := range part {
			if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune("._-+@", r) {
				return "", ErrSSHArbitraryShell
			}
		}
	}
	clean := path.Clean(raw)
	if clean == "/" {
		return "", fmt.Errorf("%w: cannot capture root directory", ErrSSHPathNotAllowed)
	}
	return clean, nil
}

// ValidateRestrictedSSHPath applies the same policy to stored roots and requests.
func ValidateRestrictedSSHPath(allowedPaths []string, requested string) (string, error) {
	cleanReq, err := cleanSSHPath(requested)
	if err != nil {
		return "", err
	}

	for _, rawAllow := range allowedPaths {
		allow, err := cleanSSHPath(rawAllow)
		if err != nil {
			continue
		}
		if cleanReq == allow || strings.HasPrefix(cleanReq, allow+"/") {
			return cleanReq, nil
		}
	}
	return "", fmt.Errorf("%w: %s not in allowed paths", ErrSSHPathNotAllowed, cleanReq)
}

// BuildPinnedTarCommand builds the ONLY remote command permitted for restricted SSH capture:
// read-only tar stream of a validated single directory without arbitrary shell chaining.
func BuildPinnedTarCommand(validatedPath string) (string, error) {
	clean, err := cleanSSHPath(validatedPath)
	if err != nil {
		return "", err
	}
	// cleanSSHPath excludes single quotes. Quote both arguments independently
	// and terminate option processing even for tar implementations using getopt.
	return fmt.Sprintf("tar -cf - -C '%s' -- '%s'", path.Dir(clean), path.Base(clean)), nil
}

// CaptureRestrictedSSH connects to a remote SSH host with strict SHA-256 host key fingerprint pinning,
// executes ONLY the fixed read-only tar capture template over an allowed directory, and extracts
// verified regular files safely into DestDir.
func CaptureRestrictedSSH(ctx context.Context, spec RestrictedSSHSpec) (*RestrictedSSHResult, error) {
	if strings.TrimSpace(spec.Host) == "" || strings.TrimSpace(spec.Username) == "" {
		return nil, errors.New("host and username are required")
	}
	expectedFP := strings.TrimSpace(spec.HostKeyFingerprint)
	if expectedFP == "" {
		return nil, errors.New("pinned hostKeyFingerprint is required")
	}
	validatedPath, err := ValidateRestrictedSSHPath(spec.AllowedPaths, spec.RequestedPath)
	if err != nil {
		return nil, err
	}
	fixedCmd, err := BuildPinnedTarCommand(validatedPath)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(spec.DestDir) || filepath.Clean(spec.DestDir) != spec.DestDir {
		return nil, errors.New("SSH capture destination must be a canonical absolute path")
	}

	port := spec.Port
	if port <= 0 {
		port = 22
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	var authMethods []ssh.AuthMethod
	if len(spec.PrivateKeyPEM) > 0 {
		signer, err := ssh.ParsePrivateKey(spec.PrivateKeyPEM)
		if err != nil {
			return nil, fmt.Errorf("parse ssh private key: %w", err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}
	if spec.Password != "" {
		authMethods = append(authMethods, ssh.Password(spec.Password))
	}
	if len(authMethods) == 0 {
		return nil, errors.New("SSH authentication credential is required")
	}

	var hostKeyMismatch bool
	var observedFP string

	cfg := &ssh.ClientConfig{
		User:    spec.Username,
		Auth:    authMethods,
		Timeout: timeout,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			observedFP = ssh.FingerprintSHA256(key)
			if observedFP != expectedFP {
				hostKeyMismatch = true
				return fmt.Errorf("%w: expected %s, got %s", ErrSSHHostKeyChanged, expectedFP, observedFP)
			}
			return nil
		},
	}

	start := time.Now()
	addr := net.JoinHostPort(spec.Host, fmt.Sprintf("%d", port))
	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%w (%s): %v", ErrSSHSourceOffline, addr, err)
	}
	defer rawConn.Close()

	c, chans, reqs, err := ssh.NewClientConn(rawConn, addr, cfg)
	if err != nil {
		if hostKeyMismatch {
			return nil, fmt.Errorf("%w: expected=%s observed=%s", ErrSSHHostKeyChanged, expectedFP, observedFP)
		}
		return nil, fmt.Errorf("ssh handshake/auth failed (%s): %w", addr, err)
	}
	client := ssh.NewClient(c, chans, reqs)
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh new session: %w", err)
	}
	defer sess.Close()

	stdout, err := sess.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr

	if err := sess.Start(fixedCmd); err != nil {
		return nil, fmt.Errorf("ssh start capture template: %w", err)
	}

	filesCount, totalBytes, treeHash, extractErr := safeExtractSSHTarStream(stdout, spec.DestDir)
	if extractErr != nil {
		// Do not wait for a sender blocked on a stream we stopped reading.
		return nil, extractErr
	}
	if waitErr := sess.Wait(); waitErr != nil {
		return nil, fmt.Errorf("ssh capture command failed: %v: %s", waitErr, strings.TrimSpace(stderr.String()))
	}

	return &RestrictedSSHResult{
		Host:            spec.Host,
		Port:            port,
		VerifiedHostKey: observedFP,
		CapturedPath:    validatedPath,
		DestDir:         spec.DestDir,
		FixedCommand:    fixedCmd,
		ExtractedFiles:  filesCount,
		TotalBytes:      totalBytes,
		TreeSHA256:      treeHash,
		DurationMs:      time.Since(start).Milliseconds(),
	}, nil
}

func safeExtractSSHTarStream(r io.Reader, destDir string) (int, int64, string, error) {
	return extractSSHTar(r, destDir, maxSSHArchiveEntries, maxSSHArchiveBytes)
}

// Open each child relative to its parent. A pre-existing symlink must not
// redirect creation of either the destination or an archive subdirectory.
func openSSHSubdir(parent *os.Root, dir string) (*os.Root, error) {
	current, err := parent.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for component := range strings.SplitSeq(dir, string(filepath.Separator)) {
		if component == "." || component == "" {
			continue
		}
		info, err := current.Lstat(component)
		if errors.Is(err, os.ErrNotExist) {
			err = current.Mkdir(component, 0o750)
		} else if err == nil && !info.IsDir() {
			err = ErrSSHUnsafeArchivePath
		}
		if err != nil {
			current.Close()
			return nil, err
		}
		next, err := current.OpenRoot(component)
		current.Close()
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

func extractSSHTar(r io.Reader, destDir string, maxEntries int, maxBytes int64) (int, int64, string, error) {
	volume := filepath.VolumeName(destDir) + string(filepath.Separator)
	if !filepath.IsAbs(destDir) || filepath.Clean(destDir) != destDir || destDir == volume {
		return 0, 0, "", ErrSSHUnsafeArchivePath
	}
	base, err := os.OpenRoot(volume)
	if err != nil {
		return 0, 0, "", err
	}
	root, err := openSSHSubdir(base, strings.TrimPrefix(destDir, volume))
	base.Close()
	if err != nil {
		return 0, 0, "", err
	}
	defer root.Close()
	// Recheck after the SSH handshake using the actual extraction handle.
	dir, err := root.Open(".")
	if err != nil {
		return 0, 0, "", err
	}
	_, err = dir.Readdirnames(1)
	dir.Close()
	if err == nil {
		return 0, 0, "", fmt.Errorf("%w: destination is not empty", ErrSSHUnsafeArchivePath)
	}
	if !errors.Is(err, io.EOF) {
		return 0, 0, "", err
	}

	tr := tar.NewReader(r)
	h := sha256.New()
	count := 0
	var totalBytes int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, 0, "", err
		}
		if maxEntries <= 0 || hdr.Size < 0 || hdr.Size > maxBytes-totalBytes {
			return 0, 0, "", ErrSSHArchiveLimit
		}
		maxEntries--
		name := hdr.Name
		switch hdr.Typeflag {
		case tar.TypeDir:
			name = strings.TrimSuffix(name, "/")
		case tar.TypeReg, tar.TypeRegA:
		default:
			return 0, 0, "", fmt.Errorf("%w: disallowed entry type %q", ErrSSHUnsafeArchivePath, name)
		}
		clean, err := filepath.Localize(name)
		if err != nil || clean == "." || strings.ContainsAny(name, `\:`) {
			return 0, 0, "", fmt.Errorf("%w: %q", ErrSSHUnsafeArchivePath, name)
		}
		parent := filepath.Dir(clean)
		if hdr.Typeflag == tar.TypeDir {
			parent = clean
		}
		subdir, err := openSSHSubdir(root, parent)
		if err != nil {
			return 0, 0, "", err
		}
		if hdr.Typeflag == tar.TypeDir {
			subdir.Close()
			continue
		}
		mode := os.FileMode(hdr.Mode) & 0o666
		if mode == 0 {
			mode = 0o640
		}
		out, err := subdir.OpenFile(filepath.Base(clean), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		subdir.Close()
		if err != nil {
			return 0, 0, "", err
		}
		_, _ = io.WriteString(h, filepath.ToSlash(clean)+"\x00")
		n, copyErr := io.Copy(io.MultiWriter(out, h), tr)
		closeErr := out.Close()
		if copyErr != nil {
			return 0, 0, "", copyErr
		}
		if closeErr != nil {
			return 0, 0, "", closeErr
		}
		count++
		totalBytes += n
	}
	return count, totalBytes, hex.EncodeToString(h.Sum(nil)), nil
}
