package modelmetadata

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"
)

const hgnHeaderSize = 104

// parseHalogen discovers standalone Halogen HGN1 v2 trunks by probing *.hgn
// headers rather than hardcoding checkpoint filenames. Companion sidecars
// (n-gram tables, vision towers, draft heads) and non-HGN1 files can coexist
// in the same repository.
func parseHalogen(ctx context.Context, in Input, files FileView) (RuleResult, error) {
	items, err := files.ReadDir(ctx, in.Path)
	if err != nil {
		return RuleResult{}, err
	}
	var r RuleResult
	var corrupt []string
	checkedCompanions := map[string]struct{}{}
	for _, item := range items {
		if item.IsDir || !strings.HasSuffix(strings.ToLower(item.Name), ".hgn") {
			continue
		}
		name := path.Join(in.Path, item.Name)
		modelID, status, err := probeHGN(ctx, files, name)
		if err != nil {
			return r, err
		}
		switch status {
		case hgnNotMagic:
			continue
		case hgnCorrupt:
			corrupt = append(corrupt, name)
			continue
		case hgnValid:
			if isHalogenCompanionID(modelID) {
				continue
			}
		}
		// The validated trunk identifies a standalone model even when
		// a surrounding repository also lists the directory as a component.
		tokenizer := path.Join(in.Path, "tokenizer/tokenizer.json")
		entry := Entry{
			Path: in.Path, Format: "halogen", Independent: true,
			Files: []string{name, tokenizer},
		}
		issues, err := checkRequired(ctx, &entry, files)
		if err != nil {
			return r, err
		}
		if !entry.Incomplete {
			// A Git checkout may contain the small LFS pointer instead of tokenizer JSON.
			const pointer = "version https://git-lfs.github.com/spec/v1"
			prefix, err := files.ReadRange(ctx, tokenizer, 0, int64(len(pointer)))
			if err != nil && !errors.Is(err, io.EOF) {
				return r, metadataError(tokenizer, err)
			}
			if string(prefix) == pointer {
				entry.Incomplete = true
				issues = append(issues, Issue{Path: tokenizer, Code: "invalid_metadata", Detail: "Git LFS pointer: download the tokenizer contents"})
			}
		}
		if modelID == "qwen3.8-flash-next-v2" {
			table := path.Join(in.Path, "qwen38-flash-next-ngram.hgn")
			checkedCompanions[table] = struct{}{}
			entry.Files = append(entry.Files, table)
			ok, err := validHGN(ctx, files, table, "qwen3.8-flash-next-ngram")
			switch {
			case errors.Is(err, fs.ErrNotExist):
				entry.Missing = append(entry.Missing, table)
			case err != nil:
				return r, err
			case !ok:
				issues = append(issues, Issue{Path: table, Code: "invalid_metadata", Detail: "expected a complete Halogen n-gram checkpoint"})
			}
			entry.Incomplete = entry.Incomplete || !ok
		}
		r.Entries = append(r.Entries, entry)
		r.Issues = append(r.Issues, issues...)
	}
	for _, name := range corrupt {
		if _, alreadyReported := checkedCompanions[name]; alreadyReported {
			continue
		}
		r.Issues = append(r.Issues, unrecognized(name, "Halogen checkpoint header, identity or file size does not match").Issues...)
	}
	return r, nil
}

type hgnProbeStatus int

const (
	hgnNotMagic hgnProbeStatus = iota
	hgnCorrupt
	hgnValid
)

func isHalogenCompanionID(modelID string) bool {
	lower := strings.ToLower(modelID)
	for _, suffix := range []string{"-ngram", "-vision", "-draft"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// probeHGN reads the fixed 104-byte HGN1 v2 header (the mmap table can exceed
// 50 GB). Files that do not begin with the HGN1 magic are ignored as unrelated
// sidecars; files that do begin with HGN1 must match version 2, exact file
// length, and a non-empty model ID at offset 40..104.
func probeHGN(ctx context.Context, files FileView, name string) (string, hgnProbeStatus, error) {
	info, err := files.Stat(ctx, name)
	if err != nil {
		return "", hgnNotMagic, metadataError(name, err)
	}
	if info.IsDir {
		return "", hgnNotMagic, nil
	}
	if info.Size < 4 {
		return "", hgnNotMagic, nil
	}
	toRead := int64(hgnHeaderSize)
	if info.Size < toRead {
		toRead = info.Size
	}
	h, err := files.ReadRange(ctx, name, 0, toRead)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", hgnNotMagic, metadataError(name, err)
	}
	if len(h) < 4 || string(h[:4]) != "HGN1" {
		return "", hgnNotMagic, nil
	}
	if info.Size <= hgnHeaderSize || len(h) != hgnHeaderSize ||
		binary.LittleEndian.Uint32(h[4:8]) != 2 ||
		binary.LittleEndian.Uint64(h[32:40]) != uint64(info.Size) {
		return "", hgnCorrupt, nil
	}
	modelID := strings.TrimRight(string(h[40:]), "\x00")
	if modelID == "" || strings.ContainsAny(modelID, "\x00\r\n") {
		return "", hgnCorrupt, nil
	}
	return modelID, hgnValid, nil
}

// Validate a specific companion HGN1 v2 checkpoint against its expected model ID.
func validHGN(ctx context.Context, files FileView, name, modelID string) (bool, error) {
	got, status, err := probeHGN(ctx, files, name)
	if err != nil {
		return false, err
	}
	return status == hgnValid && got == modelID, nil
}
