package agent

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Bound disconnect latency even in a multi-gigabyte regular file.
type restoreReader struct {
	ctx  context.Context
	r    io.Reader
	read int64
}

func (r *restoreReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	r.read += int64(n)
	return n, err
}

func (r *restoreReceiver) verify(ctx context.Context, digest string) bool {
	if len(digest) != sha256.Size*2 || r.offset < 1024 || r.offset%512 != 0 {
		return false
	}
	if _, err := r.file.Seek(0, io.SeekStart); err != nil {
		return false
	}
	// Validate the entire archive, including the end marker, before even
	// creating the target. Hash the staged bytes, not just the wire chunks.
	h := sha256.New()
	if !walkRestoreTar(ctx, io.TeeReader(r.file, h), nil) || digest != hex.EncodeToString(h.Sum(nil)) {
		return false
	}
	_, err := r.file.Seek(0, io.SeekStart)
	return err == nil && ctx.Err() == nil
}

func restoreEntryName(h *tar.Header) (string, bool) {
	name := h.Name
	switch h.Typeflag {
	case tar.TypeDir:
		if h.Size != 0 {
			return "", false
		}
		name = strings.TrimSuffix(name, "/")
	case tar.TypeReg:
	default:
		return "", false
	}
	if name == "." || len(name) > 4096 || !fs.ValidPath(name) || !filepath.IsLocal(filepath.FromSlash(name)) ||
		h.Linkname != "" || strings.ContainsAny(name, "\\:\x00\r\n") {
		return "", false
	}
	for component := range strings.SplitSeq(name, "/") {
		if strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") {
			return "", false
		}
	}
	for key := range h.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse") {
			return "", false
		}
	}
	return name, true
}

// A nil destination is the validation pass. Never trust archived ownership,
// permissions, xattrs or timestamps. Retain identities, not one FD per folder.
func walkRestoreTar(ctx context.Context, src io.Reader, dst *os.Root) bool {
	input := &restoreReader{ctx: ctx, r: src}
	tr := tar.NewReader(input)
	dirs := map[string]bool{".": true}
	opened := map[string]os.FileInfo{}
	for {
		before := input.read
		h, err := tr.Next()
		if err == io.EOF {
			// archive/tar accepts a missing end marker and ignores appended
			// streams. Our sender always writes exactly two zero blocks.
			var extra [1]byte
			n, end := input.Read(extra[:])
			return n == 0 && end == io.EOF && input.read-before >= 1024
		}
		if err != nil {
			return false
		}
		name, ok := restoreEntryName(h)
		parent := path.Dir(name)
		if _, exists := dirs[name]; !ok || exists || !dirs[parent] {
			return false
		}
		dirs[name] = h.Typeflag == tar.TypeDir
		if dst == nil {
			if n, err := io.Copy(io.Discard, tr); err != nil || n != h.Size {
				return false
			}
			continue
		}
		dir := dst
		if parent != "." {
			dir, err = restoreChild(dst, filepath.FromSlash(parent))
			if err != nil {
				return false
			}
			info, err := dir.Stat(".")
			if err != nil || !os.SameFile(info, opened[parent]) {
				dir.Close()
				return false
			}
		}
		base := path.Base(name)
		if dirs[name] {
			if err = dir.Mkdir(base, 0700); err == nil {
				opened[name], err = dir.Lstat(base)
				if err == nil && !opened[name].IsDir() {
					err = ErrPathNotAllowed
				}
			}
		} else {
			err = writeRestoreFile(dir, base, tr, h.Size)
		}
		if dir != dst {
			dir.Close()
		}
		if err != nil {
			return false
		}
	}
}

func writeRestoreFile(dir *os.Root, base string, in io.Reader, size int64) error {
	f, err := dir.OpenFile(base, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if !privateRestoreFile(f) {
		f.Close()
		return ErrPathNotAllowed
	}
	n, err := io.Copy(f, in)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if n != size {
		return io.ErrUnexpectedEOF
	}
	return closeErr
}
