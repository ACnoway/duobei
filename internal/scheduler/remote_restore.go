package scheduler

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/gateway"
	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

// SetRestoreGateway is called once at server construction, before accepting jobs.
func (r *Runner) SetRestoreGateway(g *gateway.Gateway) { r.restoreGateway = g }

func (r *Runner) checkRestoreDestination(ctx context.Context, owner string, req *RestoreRequest) (*gateway.RestoreSession, error) {
	// Legacy clients omitted the device. An explicit selection must resolve to
	// the owner's node, and only the selected machine may interpret its path.
	if req.TargetNodeID != "" {
		if r.restoreGateway == nil {
			return nil, gateway.ErrRestoreDevice
		}
		remote, err := r.restoreGateway.RestoreDestination(ctx, owner, req.TargetNodeID)
		if err != nil {
			return nil, err
		}
		if remote != nil {
			_, err := remote.Command(ctx, protocol.RestoreCommand{Action: "check", TargetDir: req.TargetDir})
			return remote, err
		}
	}
	if !filepath.IsAbs(req.TargetDir) {
		return nil, gateway.ErrRestoreDenied
	}
	path, err := agent.ValidateAllowedPath(req.TargetDir, r.agentCfg.AllowedRestores)
	if err != nil || (req.TargetNodeID != "" && path != req.TargetDir) {
		return nil, gateway.ErrRestoreDenied
	}
	protected, err := r.db.LocalExclusions(ctx, "", "", r.agentCfg.LocalExclusions())
	if err != nil || agent.CheckNoOverlap([]string{path}, protected) != nil {
		return nil, gateway.ErrRestoreDenied
	}
	if err := agent.CheckEmptyDir(path); err != nil {
		return nil, store.ErrConflict
	}
	req.TargetDir = path
	return nil, nil
}

var (
	errStage    = errors.New("面板暂存快照失败，请检查仓库访问权限和面板临时空间")
	errEntry    = errors.New("远程恢复仅支持普通文件和目录，请检查快照中的链接、特殊文件或不兼容的文件名")
	errDelivery = errors.New("远程恢复未确认完成，请核查目标目录、设备连接和可用空间后再试")
)

func (r *Runner) runRestore(spec engine.RestoreSpec, remote *gateway.RestoreSession) (*engine.RestoreResult, error) {
	if remote == nil {
		return r.restic.Restore(context.Background(), spec, nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	go func() {
		select {
		case <-remote.Closed():
			cancel()
		case <-ctx.Done():
		}
	}()
	// Keep credentials and the repository on the panel. Even if Restic restores
	// broad permissions on the tree root, its random parent stays private.
	work := r.agentCfg.WorkDir
	if work == "" || os.MkdirAll(work, 0700) != nil {
		return nil, errStage
	}
	stage, err := os.MkdirTemp(work, "restore-")
	if err != nil {
		return nil, errStage
	}
	defer os.RemoveAll(stage)
	target := spec.TargetDir
	spec.TargetDir = filepath.Join(stage, "tree")
	res, err := r.restic.Restore(ctx, spec, nil)
	if ctx.Err() != nil {
		return nil, errDelivery
	}
	if err != nil {
		return nil, errStage
	}
	root, err := os.OpenRoot(spec.TargetDir)
	if err != nil {
		return nil, errStage
	}
	defer root.Close()
	if err := deliverRestore(ctx, remote, target, root.FS()); err != nil {
		if errors.Is(err, errEntry) {
			return nil, errEntry
		}
		return nil, errDelivery
	}
	res.TargetDir = target
	res.SafeMessage = "目标设备已确认恢复完成"
	return res, nil
}

type restoreStream struct {
	ctx    context.Context
	remote *gateway.RestoreSession
	id     string
	offset int64
}

func (s *restoreStream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), protocol.RestoreChunkSize)
		_, err := s.remote.Command(s.ctx, protocol.RestoreCommand{Action: "data", TransferID: s.id, Offset: s.offset, Chunk: p[:n]})
		if err != nil {
			return written, err
		}
		s.offset += int64(n)
		written += n
		p = p[n:]
	}
	return written, nil
}

func deliverRestore(ctx context.Context, remote *gateway.RestoreSession, target string, tree fs.FS) (err error) {
	stream := &restoreStream{ctx: ctx, remote: remote, id: store.NewID("xfer")}
	defer func() {
		if err != nil {
			abort, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = remote.Command(abort, protocol.RestoreCommand{Action: "abort", TransferID: stream.id})
		}
	}()
	if _, err = remote.Command(ctx, protocol.RestoreCommand{Action: "begin", TargetDir: target, TransferID: stream.id}); err != nil {
		return err
	}
	digest := sha256.New()
	buf := bufio.NewWriterSize(io.MultiWriter(stream, digest), protocol.RestoreChunkSize)
	if err = writeRestoreTar(ctx, tree, buf); err != nil {
		return err
	}
	if err = buf.Flush(); err != nil {
		return err
	}
	_, err = remote.Command(ctx, protocol.RestoreCommand{Action: "finish", TransferID: stream.id, Offset: stream.offset, Digest: hex.EncodeToString(digest.Sum(nil))})
	return err
}

// Parent first, with only the relative path, kind, size and bytes on the wire.
func writeRestoreTar(ctx context.Context, tree fs.FS, dst io.Writer) error {
	tw := tar.NewWriter(dst)
	err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if name == "." {
			return nil
		}
		if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00\r\n") || len(name) > 4096 || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
			return errEntry
		}
		if d.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir})
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return errEntry
		}
		f, err := tree.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		if err = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: info.Size()}); err != nil {
			return err
		}
		_, err = io.CopyN(tw, f, info.Size())
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}
