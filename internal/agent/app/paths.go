package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// nodePaths owns stateless path-addressed reads (fs.* RPCs and large file
// streams). It keeps no per-node state (ADR 0066).
type nodePaths struct{}

var pathsHandlers = map[string]func(*nodePaths, context.Context, json.RawMessage) (any, error){
	proto.RPCFSList:     (*nodePaths).rpcFSList,
	proto.RPCFSReadFile: (*nodePaths).rpcFSReadFile,
	proto.RPCFSStat:     (*nodePaths).rpcFSStat,
}

func (p *nodePaths) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := pathsHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(p, ctx, raw) }
	}
	return nil
}

// rpcFSList lists a directory for the file browser / model registration RPC.
type fsListParams struct {
	Path string `json:"path"`
}

type fsEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

func (*nodePaths) rpcFSList(_ context.Context, params json.RawMessage) (any, error) {
	var p fsListParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.Path == "" {
		p.Path = "/"
	}
	entries, err := os.ReadDir(p.Path)
	if err != nil {
		return nil, err
	}
	out := make([]fsEntry, 0, len(entries))
	for _, e := range entries {
		info, _ := e.Info()
		var size int64
		if info != nil {
			size = info.Size()
		}
		out = append(out, fsEntry{Name: e.Name(), IsDir: e.IsDir(), Size: size})
	}
	return map[string]any{"path": p.Path, "entries": out}, nil
}

type fsReadFileParams struct {
	Path     string `json:"path"`
	MaxBytes int64  `json:"max_bytes,omitempty"`
	// MissingOK asks for an absent file to be answered as {"missing": true}
	// rather than as an error, for a caller to whom the file is optional: an
	// RPC error cannot tell "not there" from "could not look".
	MissingOK bool `json:"missing_ok,omitempty"`
}

// rpcFSStat answers existence and file type for one path. It is deliberately
// not "stat anything the server likes for its own sake": the caller uses it to
// check a candidate file it already knows the name of, before either adopting
// the path or transferring its bytes.
func (*nodePaths) rpcFSStat(_ context.Context, params json.RawMessage) (any, error) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	p.Path = filepath.Clean(strings.TrimSpace(p.Path))
	if p.Path == "." || p.Path == "" {
		return nil, fmt.Errorf("path is required")
	}
	info, err := os.Stat(p.Path)
	if errors.Is(err, fs.ErrNotExist) {
		// Same sentence os.Stat writes, plus the code the server reads.
		return nil, &proto.RPCError{Code: proto.ErrorPathNotFound, Message: err.Error(), Params: map[string]any{"path": p.Path}}
	}
	if err != nil {
		return nil, err
	}
	return proto.FSStatResult{Path: p.Path, SizeBytes: info.Size(), Regular: info.Mode().IsRegular(), Dir: info.IsDir()}, nil
}

// rpcFSReadFile is intentionally bounded: the server only needs config.json
// and a README preview, never an arbitrary large file or a model weight.
func (*nodePaths) rpcFSReadFile(_ context.Context, params json.RawMessage) (any, error) {
	var p fsReadFileParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	p.Path = filepath.Clean(strings.TrimSpace(p.Path))
	if p.Path == "." || p.Path == "" {
		return nil, fmt.Errorf("path is required")
	}
	if p.MaxBytes <= 0 || p.MaxBytes > 512*1024 {
		p.MaxBytes = 512 * 1024
	}
	info, err := os.Stat(p.Path)
	if err != nil {
		if p.MissingOK && errors.Is(err, fs.ErrNotExist) {
			return map[string]any{"path": p.Path, "missing": true}, nil
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path is not a regular file: %s", p.Path)
	}
	f, err := os.Open(p.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, p.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	truncated := int64(len(b)) > p.MaxBytes
	if truncated {
		b = b[:p.MaxBytes]
	}
	return map[string]any{"path": p.Path, "content": string(b), "size_bytes": info.Size(), "truncated": truncated}, nil
}
