package batch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// segmentFetchRetryBase is the initial wait before retrying a segment fetch
// when no holder answered yet (e.g. a holder has not derived the new wanted
// set or is restarting).
const segmentFetchRetryBase = 2 * time.Second

// openOrRestorePartial opens the batch's partial result file for appending.
// On a single server it uses the local file at CheckpointOffset. On a member
// of a control-plane cluster it keeps a local partial file whose prefix
// matches the committed ResultSegments (same-member restart, ADR 0120
// decision 1.4), and otherwise reconstructs the file from ResultSegments
// before rewinding checkpoint_offset and counts to match.
func (r *run) openOrRestorePartial(ctx context.Context) (*partial, error) {
	s := r.svc
	path := s.partialPath(r.b.ID)
	if !s.cfg.Materials.Replicated() {
		return openPartial(path, r.b.CheckpointOffset)
	}
	replicated := ReplicatedBytes(r.b.ResultSegments)
	if len(r.b.ResultSegments) == 0 {
		p, err := openPartial(path, r.b.CheckpointOffset)
		if err != nil {
			return nil, err
		}
		if p.offset != r.b.CheckpointOffset {
			r.syncProgressToPartial(ctx, p)
		}
		return p, nil
	}
	if localMatchesSegments(path, r.b.ResultSegments) {
		target := replicated
		if info, err := os.Stat(path); err == nil && r.b.CheckpointOffset >= replicated && info.Size() >= r.b.CheckpointOffset {
			target = r.b.CheckpointOffset
		}
		if p, err := openPartial(path, target); err == nil {
			if p.offset != r.b.CheckpointOffset {
				r.syncProgressToPartial(ctx, p)
			}
			return p, nil
		}
		// A corrupt unsealed tail past the replicated segments does not
		// invalidate the replicated prefix: fall back to replicated.
		if target > replicated {
			if p, err := openPartial(path, replicated); err == nil {
				r.syncProgressToPartial(ctx, p)
				return p, nil
			}
		}
	}
	if err := r.rebuildPartialFromSegments(ctx, path, r.b.ResultSegments); err != nil {
		return nil, err
	}
	p, err := openPartial(path, replicated)
	if err != nil {
		return nil, err
	}
	// ADR 0120 decision 1.4: before resuming on the new leader, write
	// checkpoint_offset = sum of segment lengths (and matching counts) so the
	// batch row agrees with the reconstructed partial file.
	r.syncProgressToPartial(ctx, p)
	return p, nil
}

func (r *run) syncProgressToPartial(ctx context.Context, p *partial) {
	c, f := p.counts()
	off := p.offsetNow()
	if err := r.svc.repo.SaveProgress(ctx, r.b.ID, Progress{Completed: c, Failed: f, Offset: off}); err != nil && ctx.Err() == nil {
		r.log("sync progress to partial file", "offset", off, "err", err)
	}
}

// localMatchesSegments reports whether path exists as a regular file at least
// ReplicatedBytes(segments) long whose prefix matches every segment's digest.
func localMatchesSegments(path string, segments []ResultSegment) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < ReplicatedBytes(segments) {
		return false
	}
	h := sha256.New()
	for _, seg := range segments {
		h.Reset()
		n, err := io.CopyN(h, f, seg.Bytes)
		if err != nil || n != seg.Bytes || hex.EncodeToString(h.Sum(nil)) != seg.SHA256 {
			return false
		}
	}
	return true
}

// rebuildPartialFromSegments fetches each segment in order and atomically
// writes the concatenated partial file to partialPath. Transient holder
// unavailability is retried until a holder serves the segment or ctx ends.
func (r *run) rebuildPartialFromSegments(ctx context.Context, partialPath string, segments []ResultSegment) error {
	s := r.svc
	if err := os.MkdirAll(s.cfg.Dir, 0o750); err != nil {
		return err
	}
	tmpOut, err := os.CreateTemp(s.cfg.Dir, "rebuild-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpOut.Name()
	keep := false
	defer func() {
		if !keep {
			_ = tmpOut.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	for i, seg := range segments {
		if err := r.appendSegmentBytes(ctx, tmpOut, i, seg); err != nil {
			return err
		}
	}
	if err := tmpOut.Sync(); err != nil {
		return err
	}
	if err := tmpOut.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, partialPath); err != nil {
		return err
	}
	keep = true
	return nil
}

func (r *run) appendSegmentBytes(ctx context.Context, dst *os.File, index int, seg ResultSegment) error {
	s := r.svc
	// A segment already materialized in batch-files/ by background completion
	// avoids an extra copy when its size and digest match.
	localSeg := filepath.Join(s.cfg.Dir, SegmentFileName(seg.SHA256))
	if ok, err := copyVerifiedFile(dst, localSeg, seg); err != nil {
		return err
	} else if ok {
		return nil
	}
	retry := segmentFetchRetryBase
	for {
		tmpSeg, err := os.CreateTemp(s.cfg.Dir, "seg-fetch-*.tmp")
		if err != nil {
			return err
		}
		segPath := tmpSeg.Name()
		_ = tmpSeg.Close()
		ref := memberdata.Ref{Class: memberdata.ClassBatchFile, Name: seg.SHA256, SHA256: seg.SHA256, Size: seg.Bytes}
		err = s.cfg.Materials.Fetch(ctx, ref, segPath)
		if err == nil {
			ok, cerr := copyVerifiedFile(dst, segPath, seg)
			_ = os.Remove(segPath)
			if cerr != nil {
				return cerr
			}
			if !ok {
				return fmt.Errorf("fetched segment %d did not match digest %s (%d bytes)", index, seg.SHA256, seg.Bytes)
			}
			return nil
		}
		_ = os.Remove(segPath)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !memberdata.FetchFailed(err) {
			return err
		}
		r.log("a result segment could not be fetched from any member; trying again", "segment", index, "digest", seg.SHA256, "bytes", seg.Bytes, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.cfg.Clock.After(retry):
		}
		retry = min(retry*2, holdRecheck)
	}
}

// copyVerifiedFile copies src to dst when src is a regular file of seg.Bytes
// whose SHA-256 equals seg.SHA256. It verifies before writing to dst so a
// bad file leaves dst untouched.
func copyVerifiedFile(dst *os.File, src string, seg ResultSegment) (bool, error) {
	f, err := os.Open(src)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != seg.Bytes {
		return false, nil
	}
	h := sha256.New()
	if n, err := io.Copy(h, f); err != nil || n != seg.Bytes || hex.EncodeToString(h.Sum(nil)) != seg.SHA256 {
		return false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	n, err := io.Copy(dst, f)
	if err != nil {
		return false, err
	}
	if n != seg.Bytes {
		return false, fmt.Errorf("short copy of segment %s: %d of %d bytes", seg.SHA256, n, seg.Bytes)
	}
	return true, nil
}
