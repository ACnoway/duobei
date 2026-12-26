package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/ACnoway/duobei/internal/protocol"
)

// NewID currently uses 12 random bytes; also accept the 16-byte wire IDs.
var transferID = regexp.MustCompile(`^xfer_([0-9a-f]{24}|[0-9a-f]{32})$`)

const restoreIdle = 10 * time.Minute

func (s *taskSession) queueRestore(env protocol.Envelope) {
	if env.NodeID == "" || env.Generation <= 0 || !validAttemptID(env.MessageID) || env.AttemptID != "" || env.Epoch != 0 || env.Seq != 0 {
		return
	}
	if !s.client.Cfg.EnableRestore {
		s.restoreReply(env.MessageID, protocol.RestoreReply{Code: "denied"})
		return
	}
	// Never wait for filesystem IO (or buffer an unlimited number of chunks)
	// in the control/heartbeat loop. One worker owns all state per connection.
	if s.restores == nil {
		s.restores = make(chan protocol.Envelope, 2)
		s.workers.Go(s.receiveRestores)
	}
	select {
	case s.restores <- env:
	default:
		s.restoreReply(env.MessageID, protocol.RestoreReply{Code: "busy"})
	}
}

func (s *taskSession) restoreReply(id string, reply protocol.RestoreReply) {
	raw, _ := json.Marshal(reply)
	s.send(protocol.Envelope{Type: protocol.TypeRestoreReply, MessageID: id, Payload: raw})
}

func (cfg Config) withTLSPaths(opts TLSOptions) Config {
	cfg.ProtectedPaths = slices.Concat(cfg.ProtectedPaths, []string{opts.KeyFile, opts.CertFile, opts.CAFile})
	return cfg
}

func (s *taskSession) receiveRestores() {
	cfg := s.client.Cfg.withTLSPaths(s.client.TLSOpts)
	var r restoreReceiver
	defer r.reset()
	timer := time.NewTimer(restoreIdle)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			r.reset()
		case env := <-s.restores:
			if s.ctx.Err() != nil {
				return
			}
			var cmd protocol.RestoreCommand
			reply := protocol.RestoreReply{Code: "denied"}
			if strictPayload(env.Payload, &cmd) {
				reply = r.command(s.ctx, cfg, cmd)
			} else {
				r.reset()
			}
			if r.file != nil && reply.Code == "ok" && (cmd.Action == "begin" || cmd.Action == "data") {
				timer.Reset(restoreIdle)
			}
			s.restoreReply(env.MessageID, reply)
		}
	}
}

type restoreReceiver struct {
	id, target, name string
	state            *os.Root
	file             *os.File
	offset           int64
}

func (r *restoreReceiver) reset() {
	if r.file != nil {
		r.file.Close()
		r.state.Remove(r.name)
		r.state.Close()
		*r = restoreReceiver{}
	}
}

// Never reinterpret a mixed command (for example a new target on finish).
func validRestoreCommand(c protocol.RestoreCommand) bool {
	if c.Action == "browse" {
		return c.TargetDir == "" && c.TransferID == "" && c.Offset == 0 && c.Chunk == nil && c.Digest == ""
	}
	if c.Root != "" || c.Directory != "" || c.Query != "" {
		return false
	}
	if c.Action == "check" {
		return c.TransferID == "" && c.Offset == 0 && c.Chunk == nil && c.Digest == ""
	}
	if !transferID.MatchString(c.TransferID) || (c.Action != "begin" && c.TargetDir != "") {
		return false
	}
	switch c.Action {
	case "begin", "abort":
		return c.Offset == 0 && c.Chunk == nil && c.Digest == ""
	case "data":
		return c.Digest == "" && len(c.Chunk) > 0 && len(c.Chunk) <= protocol.RestoreChunkSize
	case "finish":
		return c.Chunk == nil
	}
	return false
}

func (r *restoreReceiver) command(ctx context.Context, cfg Config, cmd protocol.RestoreCommand) protocol.RestoreReply {
	if !cfg.EnableRestore || ctx.Err() != nil || !validRestoreCommand(cmd) {
		r.reset()
		return protocol.RestoreReply{Code: "denied"}
	}
	if cmd.Action == "browse" {
		cfg.AllowedRestores = cfg.restoreRoots()
		return browseRestore(ctx, cfg, cfg.restoreExclusions(), cmd, true)
	}
	return protocol.RestoreReply{Code: r.transfer(ctx, cfg, cmd)}
}

func (r *restoreReceiver) transfer(ctx context.Context, cfg Config, cmd protocol.RestoreCommand) string {
	switch cmd.Action {
	case "check", "begin":
		if r.file != nil {
			return "busy"
		}
		_, code := restoreTarget(cfg, cmd.TargetDir, false)
		if code != "ok" || cmd.Action == "check" {
			return code
		}
		state, err := filepath.Abs(cfg.StateDir)
		if cfg.StateDir == "" || err != nil {
			return "failed"
		}
		dir, err := openRestoreRoot(state)
		if err != nil {
			return "failed"
		}
		if !privateRestoreDir(dir, false) {
			dir.Close()
			return "denied"
		}
		name := ".restore-" + rand.Text()
		file, err := dir.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			dir.Close()
			return "failed"
		}
		*r = restoreReceiver{id: cmd.TransferID, target: cmd.TargetDir, state: dir, name: name, file: file}
		if !privateRestoreFile(file) {
			r.reset()
			return "denied"
		}
		return "ok"
	}
	if r.file == nil || cmd.TransferID != r.id {
		return "denied"
	}
	if cmd.Action == "data" && cmd.Offset == r.offset {
		n, err := r.file.Write(cmd.Chunk)
		if err != nil || n != len(cmd.Chunk) {
			r.reset()
			return "failed"
		}
		r.offset += int64(n)
		return "ok"
	}
	defer r.reset()
	switch cmd.Action {
	case "abort":
		return "ok"
	case "finish":
		if cmd.Offset != r.offset || !r.verify(ctx, cmd.Digest) {
			return "failed"
		}
		dir, code := restoreTarget(cfg, r.target, true)
		if code != "ok" {
			return code
		}
		defer dir.Close()
		if !walkRestoreTar(ctx, r.file, dir) {
			return "failed"
		}
		return "ok"
	}
	return "denied"
}
