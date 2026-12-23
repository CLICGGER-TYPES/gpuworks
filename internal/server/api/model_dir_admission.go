package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// Registering a directory that already sits on a node takes two steps every
// entry point shares: inspectModelDir asks the node what the directory holds,
// and admitModelDir decides whether it may be registered.

// inspectModelDir asks a node what dir holds (proto.RPCModelInspectDir);
// storageID, when not 0, names the storage mount dir lies under. An agent
// that predates the call is asked to upgrade: registration decides from the
// findings only that call returns.
func (a *apiHandlers) inspectModelDir(ctx context.Context, nodeUUID, dir string, storageID uint) (modelmetadata.DirInspection, error) {
	return a.inspectDir(ctx, nodeUUID, dir, storageID, false)
}

func (a *apiHandlers) inspectLocalModelDir(ctx context.Context, nodeUUID, dir string, storageID uint) (modelmetadata.DirInspection, error) {
	return a.inspectDir(ctx, nodeUUID, dir, storageID, true)
}

func (a *apiHandlers) inspectDir(ctx context.Context, nodeUUID, dir string, storageID uint, localRegistration bool) (modelmetadata.DirInspection, error) {
	params := map[string]any{"path": dir}
	if localRegistration {
		params["local_registration"] = true
	}
	if storageID != 0 {
		params["storage_id"] = storageID
	}
	raw, err := a.d.CallNode(ctx, nodeUUID, proto.RPCModelInspectDir, params)
	if errors.Is(err, proto.ErrRPCUnknownMethod) {
		return modelmetadata.DirInspection{}, messages.WrapProductError(messages.ErrorAgentUpgradeRequired, "upgrade the agent on this node to inspect a model directory", nil, err)
	}
	if localRegistration && errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileSharedMount}) {
		return modelmetadata.DirInspection{}, messages.NewProductError(messages.ErrorModelFileSharedMount, "use the shared storage to manage this directory", nil)
	}
	if err != nil {
		return modelmetadata.DirInspection{}, err
	}
	var out modelmetadata.DirInspection
	if err := json.Unmarshal(raw, &out); err != nil {
		return modelmetadata.DirInspection{}, fmt.Errorf("decode model directory inspection: %w", err)
	}
	if localRegistration && storageID != 0 && out.StorageID != storageID {
		return modelmetadata.DirInspection{}, messages.NewProductError(messages.ErrorAgentUpgradeRequired, "upgrade the agent to verify this model in the selected storage", nil)
	}
	if out.Path == "" {
		out.Path = dir
	}
	return out, nil
}

// admissionMode is how strictly a directory is admitted.
type admissionMode int

const (
	// admitStrict admits only a complete directory: one complete model entry
	// and whole bytes.
	admitStrict admissionMode = iota
	// admitForced admits any directory whose findings are all off
	// forceRefuses: the operator's way past the recognizer being wrong.
	admitForced
)

func admissionModeFor(force bool) admissionMode {
	if force {
		return admitForced
	}
	return admitStrict
}

// forceRefuses is the checks a forced registration still refuses. Every other
// finding, one this build does not know included, is shown beside the
// registration as a warning: force exists for the recognizer being wrong, and
// listing what it may pass instead would take a code change for each new
// mistake. Add a check here only when the operator can clear it in the
// directory without GPUWorks changing, or registering past it can never help.
var forceRefuses = map[string]bool{
	// Nothing in the directory to deploy; "no bytes" leaves nothing to misjudge.
	modelmetadata.CheckEmptyModelDir: true,
	// A leftover .part is the operator's to delete, a live download's to
	// finish; registering past it would adopt half-written files.
	modelmetadata.CheckUnfinishedDownload: true,
	// A known component is owned by another model in this directory tree.
	modelmetadata.CheckModelComponent: true,
}

// admitModelDir decides whether an inspected directory may be registered in
// mode. It returns the findings a forced registration went past, to be shown
// beside it - none when the directory is complete - or a
// MODEL_DIRECTORY_REJECTED error whose params list every finding, those that
// refused it with status fail, and say whether forcing would admit it.
func admitModelDir(in modelmetadata.DirInspection, mode admissionMode) ([]dto.ModelDirFinding, error) {
	if in.Complete() {
		return nil, nil
	}
	forced := modelDirFindings(in.Findings, func(f modelmetadata.Finding) string {
		if forceRefuses[f.Check] {
			return proto.CheckFail
		}
		return proto.CheckWarn
	})
	// An incomplete directory with no finding to show cannot be told apart
	// from a broken answer.
	forceable := len(forced) > 0 && !slices.ContainsFunc(forced, func(f dto.ModelDirFinding) bool { return f.Status == proto.CheckFail })
	if mode == admitForced && forceable {
		return forced, nil
	}
	findings := forced
	if mode == admitStrict {
		findings = modelDirFindings(in.Findings, func(modelmetadata.Finding) string { return proto.CheckFail })
	}
	return nil, messages.NewProductError(messages.ErrorModelDirectoryRejected,
		"the directory cannot be registered as a model:\n"+modelmetadata.FindingsText(in.Findings),
		map[string]any{"findings": findings, "forceable": mode == admitStrict && forceable})
}

// admitInspectedDir is admitModelDir for a directory on nodeUUID, leaving in
// the server log every registration forced past findings: the findings are
// not stored with the model.
func (a *apiHandlers) admitInspectedDir(nodeUUID string, in modelmetadata.DirInspection, mode admissionMode) ([]dto.ModelDirFinding, error) {
	findings, err := admitModelDir(in, mode)
	if len(findings) > 0 && a.d.Log != nil {
		checks := make([]string, 0, len(findings))
		for _, f := range findings {
			checks = append(checks, f.Check)
		}
		a.d.Log.Warn("model directory admitted past its findings", slog.String("node", nodeUUID), slog.String("path", in.Path), slog.String("checks", strings.Join(checks, ",")))
	}
	return findings, err
}

func modelDirFindings(findings []modelmetadata.Finding, verdict func(modelmetadata.Finding) string) []dto.ModelDirFinding {
	out := make([]dto.ModelDirFinding, 0, len(findings))
	for _, f := range findings {
		out = append(out, dto.ModelDirFinding{Check: f.Check, Status: verdict(f), Path: f.Path, Detail: f.Detail})
	}
	return out
}
