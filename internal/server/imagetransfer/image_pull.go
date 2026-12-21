package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/commandlog"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/pullref"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// imagePullCandidate is one planned reference with the source label the image
// ledger records for it.
type imagePullCandidate struct {
	proto.ImagePullCandidate
	Source string
}

// PullImage asks a connected agent to pull a catalog image from the
// candidates its pull source rules give it and tag it back to the canonical
// catalog ref. An agent that walks candidates itself gets them all in one
// call; an older one gets them one by one. The agent reports terminal state
// asynchronously through status.image_node.
func (s *Service) PullImage(ctx context.Context, imageID uint, targetNodeUUID string, fetch archive.FetchRequest) (*ImageNode, error) {
	epoch, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return nil, ErrSessionsStopped
	}
	defer done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(epoch, cancel)
	defer stop()
	image, err := s.store.GetImage(imageID)
	if err != nil {
		return nil, err
	}
	target, err := s.store.NodeByUUID(targetNodeUUID)
	if err != nil {
		return nil, err
	}
	if !s.transport.Online(target.UUID) {
		return nil, errors.New("target node is offline")
	}
	if fetch.RuntimeImage != nil {
		return s.copyRuntimeImage(ctx, image, target, *fetch.RuntimeImage)
	}
	if fetch.IsLocalFetch() {
		return s.loadImageArchivePath(ctx, image, target, fetch)
	}
	if fetch.IsURLFetch() {
		// An archive URL is not a registry reference, so it never enters the
		// candidate chain: the node downloads and loads the archive instead.
		return s.loadImageArchiveURL(ctx, image, target, fetch)
	}
	candidates, err := s.pullCandidates(image, target, fetch.Copies)
	if err != nil || len(candidates) == 0 {
		if err == nil {
			err = errors.New("no image pull candidates")
		}
		return nil, err
	}
	// One id for the whole attempt chain: it is what a cancel names, and what
	// keeps a late status from an abandoned attempt out of the row that replaced
	// it.
	transferID := auth.NewUUID()
	walks := s.transport.HasCap(target.UUID, proto.CapImagePullCandidates)
	source, message := pullStartMessage(candidates, walks)
	row, started, err := s.beginImageFetch(ctx, &ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: target.ID,
		State: ImageStatePulling, Source: source, TransferID: transferID, Message: message,
	}, fetch.Force)
	if err != nil || !started {
		return row, err
	}
	if walks {
		all := make([]proto.ImagePullCandidate, 0, len(candidates))
		for _, candidate := range candidates {
			all = append(all, candidate.ImagePullCandidate)
		}
		_, callErr := s.transport.CallNode(ctx, target.UUID, proto.RPCImagePull, proto.ImagePullParams{
			EffectiveRef: candidates[0].Ref, CanonicalRef: image.ImageRef, TransferID: transferID, Candidates: all,
		})
		if callErr == nil {
			s.watchDirectImageTransfer(image.ID, target.ID)
			return row, nil
		}
		message := boundedPullMessage("image pull failed to start: " + callErr.Error())
		_ = s.store.FailImageTransferIfActive(image.ID, target.ID, transferID, message)
		return nil, callErr
	}
	pullCtx, release := s.ownImagePullFallback(epoch, transferID)
	watching := false
	defer func() {
		if !watching {
			release()
		}
	}()
	current, err := s.store.ImageNode(image.ID, target.ID)
	if err != nil || current.TransferID != transferID || current.State != ImageStatePulling {
		return current, err
	}
	immediateFailures := make([]string, 0, len(candidates))
	var productErr error
	for index, candidate := range candidates {
		if err := pullCtx.Err(); err != nil {
			return nil, err
		}
		if index > 0 {
			current, readErr := s.store.ImageNode(image.ID, target.ID)
			if readErr != nil || !imagePullAttemptCurrent(current, transferID) {
				return current, readErr
			}
			row, started, err = s.store.TryStartImageTransfer(pullCtx, current, &ImageNode{
				ImageID: image.ID, NodeID: target.ID, State: ImageStatePulling,
				Source: candidate.Source, TransferID: transferID,
				Message: boundedPullMessage(strings.Join(immediateFailures, " | ") + " | trying " + candidate.Source + " " + candidate.Ref),
			})
			if err != nil {
				return nil, err
			}
			if !started {
				return s.store.ImageNode(image.ID, target.ID)
			}
		}
		_, callErr := s.transport.CallNode(ctx, target.UUID, proto.RPCImagePull, proto.ImagePullParams{
			EffectiveRef: candidate.Ref, CanonicalRef: image.ImageRef, TransferID: transferID,
		})
		if callErr == nil {
			// The agent acknowledges the pull before the asynchronous Docker
			// operation finishes. Watch terminal failure and advance to the next
			// source without making the HTTP request wait for a large image.
			if len(candidates) > index+1 {
				watching = true
				s.transport.TrackSessionWork(func() {
					defer release()
					s.watchImagePullCandidates(pullCtx, image.ID, target.ID, target.UUID, image.ImageRef, transferID, candidates, index)
				})
			}
			// The node is doing the work, so the row only moves while the agent
			// reports. Watch for that reporting to stop, whatever the source.
			s.watchDirectImageTransfer(image.ID, target.ID)
			return row, nil
		}
		err = callErr
		if errors.Is(err, proto.ErrRPCUnknownMethod) {
			err = messages.NewProductError(
				messages.ErrorAgentUpgradeRequired,
				"The target node is running an older agent. Upgrade the agent before pulling images.",
				nil,
			)
			productErr = err
		}
		immediateFailures = append(immediateFailures, candidate.Source+": "+err.Error())
		if index+1 == len(candidates) {
			break
		}
	}
	message = "all image sources failed: " + strings.Join(immediateFailures, " | ")
	_ = s.store.FailImageTransferIfActive(image.ID, target.ID, transferID, message)
	if productErr != nil {
		return nil, productErr
	}
	return nil, errors.New(message)
}

// InspectImage reads an image's OCI metadata (entrypoint, cmd, env, declared
// volumes) from a node that holds it and records the node's immutable image
// id. The metadata is returned to the caller as a runtime fact and not stored:
// the catalog carries no launch configuration (ADR 0031).
// Sensitive environment values are redacted in successful responses.
func (s *Service) InspectImage(ctx context.Context, imageID uint, targetNodeUUID string) (proto.ImageInspectResult, error) {
	image, err := s.store.GetImage(imageID)
	if err != nil {
		return proto.ImageInspectResult{}, err
	}
	if !s.transport.Online(targetNodeUUID) {
		return proto.ImageInspectResult{}, errors.New("target node is offline")
	}
	raw, err := s.transport.CallNode(ctx, targetNodeUUID, proto.RPCImageInspect, proto.ImageInspectParams{ImageRef: image.ImageRef})
	if err != nil {
		return proto.ImageInspectResult{}, err
	}
	var result proto.ImageInspectResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, err
	}
	status := proto.ImageNodeStatus{ImageRef: image.ImageRef, State: ImageStatePresent, ImageID: result.ImageID, Message: "image metadata inspected"}
	if node, nodeErr := s.store.NodeByUUID(targetNodeUUID); nodeErr == nil {
		if _, rowErr := s.store.ImageNode(image.ID, node.ID); errors.Is(rowErr, ErrNotFound) {
			if _, upsertErr := s.store.UpsertImageNode(&ImageNode{
				ImageVersionID: image.ID,
				ImageID:        image.ID,
				NodeID:         node.ID,
				State:          ImageStatePresent,
				Source:         "inspect",
				Message:        "image metadata inspected",
			}); upsertErr != nil {
				return result, upsertErr
			}
		} else if rowErr != nil {
			return result, rowErr
		}
		if applyErr := s.store.ApplyImageNodeStatus(image.ID, node.ID, status); applyErr != nil {
			return result, applyErr
		}
	}
	result.Env = commandlog.RedactEnv(result.Env)
	return result, nil
}

func (s *Service) pullCandidates(image Image, node Node, copies []string) ([]imagePullCandidate, error) {
	planned, err := s.store.PullCandidates(image.ImageRef, node.ID, copies)
	if err != nil {
		return nil, err
	}
	out := make([]imagePullCandidate, 0, len(planned))
	for _, candidate := range planned {
		out = append(out, imagePullCandidate{ImagePullCandidate: candidate, Source: pullref.Source(candidate.Ref, image.ImageRef)})
	}
	return out, nil
}

// watchImagePullCandidates advances the pull chain for an agent that walks
// only one reference per call (it predates proto.CapImagePullCandidates),
// after the agent reports an asynchronous terminal failure. The initial HTTP
// request remains quick, while image_nodes.message retains one audit entry per
// attempted ref.
func (s *Service) watchImagePullCandidates(parent context.Context, imageID, nodeID uint, nodeUUID, canonical, transferID string, candidates []imagePullCandidate, current int) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	failures := make([]string, 0, len(candidates))
	defer func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return
		}
		message := "image pull source fallback timed out"
		if len(failures) > 0 {
			message = "all image sources failed or timed out: " + strings.Join(failures, " | ")
		}
		if fresh, err := s.store.ImageNode(imageID, nodeID); err == nil && imagePullAttemptCurrent(fresh, transferID) {
			_ = s.store.FinishImagePullIfUnchanged(context.Background(), fresh, boundedPullMessage(message))
		}
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		row, err := s.store.ImageNode(imageID, nodeID)
		if err != nil || !imagePullAttemptCurrent(row, transferID) {
			return
		}
		if row.State == ImageStatePresent {
			return
		}
		if row.State == ImageStateFailed {
			failure := strings.TrimSpace(row.Message)
			if failure == "" {
				failure = "agent reported pull failure"
			}
			failures = append(failures, row.Source+": "+failure)
			current++
			if current >= len(candidates) {
				_ = s.store.FinishImagePullIfUnchanged(ctx, row, boundedPullMessage("all image sources failed: "+strings.Join(failures, " | ")))
				return
			}
			next := candidates[current]
			_, started, err := s.store.TryStartImageTransfer(ctx, row, &ImageNode{
				ImageID: imageID, NodeID: nodeID, State: ImageStatePulling,
				Source: next.Source, TransferID: transferID,
				Message: boundedPullMessage(strings.Join(failures, " | ") + " | trying " + next.Source + " " + next.Ref),
			})
			if err != nil || !started {
				return
			}
			if _, callErr := s.transport.CallNode(ctx, nodeUUID, proto.RPCImagePull, proto.ImagePullParams{
				EffectiveRef: next.Ref, CanonicalRef: canonical, TransferID: transferID,
			}); callErr != nil {
				if ctx.Err() != nil {
					return
				}
				_ = s.store.FailImageTransferIfActive(imageID, nodeID, transferID, next.Source+": "+callErr.Error())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func pullStartMessage(candidates []imagePullCandidate, walks bool) (source, message string) {
	first := candidates[0]
	if walks && first.Rank && len(candidates) > 1 && candidates[1].Rank {
		return "", fmt.Sprintf("pulling: the node tries %d sources, nearest first", len(candidates))
	}
	return first.Source, "trying " + first.Source + " " + first.Ref
}

func boundedPullMessage(message string) string {
	message = strings.TrimSpace(message)
	if len(message) <= 500 {
		return message
	}
	return message[:497] + "..."
}
