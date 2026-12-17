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

	"golang.org/x/crypto/ssh"
)

var (
	ErrSSHHostKeyChanged    = errors.New("SSH host key fingerprint mismatch; source paused for security")
	ErrSSHPathNotAllowed    = errors.New("requested SSH capture path is outside allowed paths")
	ErrSSHArbitraryShell    = errors.New("arbitrary remote shell execution is forbidden on restricted SSH sources")
	ErrSSHSourceOffline     = errors.New("restricted SSH source is unreachable or offline")
	ErrSSHUnsafeArchivePath = errors.New("SSH capture stream contained unsafe archive path")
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
	Host               string   `json:"host"`
	Port               int      `json:"port"`
	VerifiedHostKey    string   `json:"verifiedHostKey"`
	CapturedPath       string   `json:"capturedPath"`
	DestDir            string   `json:"destDir"`
	FixedCommand       string   `json:"fixedCommand"`
	ExtractedFiles     int      `json:"extractedFiles"`
	TotalBytes         int64    `json:"totalBytes"`
	TreeSHA256         string   `json:"treeSha256"`
	DurationMs         int64    `json:"durationMs"`
}

// ValidateRestrictedSSHPath enforces strict path allowlisting and rejects any shell metacharacters.
func ValidateRestrictedSSHPath(allowedPaths []string, requested string) (string, error) {
	req := strings.TrimSpace(requested)
	if req == "" || !strings.HasPrefix(req, "/") {
		return "", fmt.Errorf("%w: path must be absolute POSIX path", ErrSSHPathNotAllowed)
	}
	if strings.ContainsAny(req, ";|&$`\r\n><\"'\\") {
		return "", fmt.Errorf("%w: disallowed metacharacters in path %q", ErrSSHArbitraryShell, req)
	}
	cleanReq := path.Clean(req)
	if strings.Contains(cleanReq, "..") {
		return "", fmt.Errorf("%w: traversal not allowed", ErrSSHPathNotAllowed)
	}

	for _, rawAllow := range allowedPaths {
		allow := path.Clean(strings.TrimSpace(rawAllow))
		if allow == "" || !strings.HasPrefix(allow, "/") {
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
	if strings.ContainsAny(validatedPath, ";|&$`\r\n><\"'\\") || !strings.HasPrefix(validatedPath, "/") {
		return "", ErrSSHArbitraryShell
	}
	parent := path.Dir(validatedPath)
	base := path.Base(validatedPath)
	if base == "." || base == "/" || base == ".." {
		return "", fmt.Errorf("%w: cannot capture root directory directly", ErrSSHPathNotAllowed)
	}
	return fmt.Sprintf("tar -cf - -C %s %s", parent, base), nil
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

	if err := os.MkdirAll(spec.DestDir, 0o750); err != nil {
		return nil, err
	}
	filesCount, totalBytes, treeHash, extractErr := safeExtractSSHTarStream(stdout, spec.DestDir)
	waitErr := sess.Wait()
	if extractErr != nil {
		return nil, extractErr
	}
	if waitErr != nil {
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
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink || hdr.Typeflag == tar.TypeChar || hdr.Typeflag == tar.TypeBlock || hdr.Typeflag == tar.TypeFifo {
			return 0, 0, "", fmt.Errorf("%w: disallowed entry type %s", ErrSSHUnsafeArchivePath, hdr.Name)
		}
		clean := filepath.Clean(filepath.FromSlash(hdr.Name))
		if clean == "." {
			continue
		}
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			return 0, 0, "", fmt.Errorf("%w: %s", ErrSSHUnsafeArchivePath, hdr.Name)
		}
		dst := filepath.Join(destDir, clean)
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(dst, 0o750); err != nil {
				return 0, 0, "", err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return 0, 0, "", err
		}
		mode := os.FileMode(hdr.Mode) & 0o666
		if mode == 0 {
			mode = 0o640
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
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
