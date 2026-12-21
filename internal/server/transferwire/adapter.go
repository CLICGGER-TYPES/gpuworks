package transferwire

import (
	"context"
	"errors"
	"log/slog"
	"reflect"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
	"gpuworks.ai/gpuworks/internal/server/imagetransfer"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
)

// NetworkPlanner is the narrow network planning surface needed by transfer
// orchestration (satisfied by *network.Service).
type NetworkPlanner interface {
	StoragePath(sourceID, targetID uint) (netplan.StoragePath, error)
	PeerRelayAllowedByID(sourceID, targetID uint) bool
}

// PullPlanner plans pull candidates and the control-plane proxy network
// (satisfied by planning.PullPlanner).
type PullPlanner interface {
	PullCandidatesForNode(nodeID uint, canonical string, copies []string) ([]proto.ImagePullCandidate, error)
	ControlPlaneNetwork() (proto.NetworkConfig, error)
}

// Config configures NewAdapter.
type Config[Row any] struct {
	Hub              *hub.Hub
	Repo             imagetransfer.Repo
	Networks         NetworkPlanner
	Planner          PullPlanner
	MapRow           func(*imagetransfer.ImageNode) Row
	NotFoundErr      error
	ReadPrivateHosts func() []string
	Logger           *slog.Logger
}

// Adapter bridges imagetransfer.Service to callers expecting Row (typically
// *store.ImageNode) and translates domain sentinels back to store/hub errors.
type Adapter[Row any] struct {
	svc         *imagetransfer.Service
	mapRow      func(*imagetransfer.ImageNode) Row
	notFoundErr error
}

// ControllerHub combines the transport hub and transfer adapter for controller.
type ControllerHub[Row any] struct {
	*hub.Hub
	*Adapter[Row]
}

// NewAdapter constructs imagetransfer.Service, registers lifecycle hooks on
// cfg.Hub, and returns an Adapter for API and controller wiring.
func NewAdapter[Row any](cfg Config[Row]) *Adapter[Row] {
	st := storeAdapter{
		Repo:        cfg.Repo,
		networks:    cfg.Networks,
		planner:     cfg.Planner,
		notFoundErr: cfg.NotFoundErr,
	}
	svc := imagetransfer.New(st, HubTransport{Hub: cfg.Hub}, cfg.Logger)
	svc.SetOutboundPrivateHostsReader(cfg.ReadPrivateHosts)
	if cfg.Hub != nil {
		cfg.Hub.SetTransferHooks(hub.TransferHooks{
			OnNodeConnected: svc.ResumeDirectImageTransfers,
			OnStartSessions: svc.RestoreImageTransferWatches,
		})
	}
	return &Adapter[Row]{svc: svc, mapRow: cfg.MapRow, notFoundErr: cfg.NotFoundErr}
}

// ControllerHub returns a combined hub + transfer adapter satisfying controller.Hub.
func (a *Adapter[Row]) ControllerHub(h *hub.Hub) ControllerHub[Row] {
	return ControllerHub[Row]{Hub: h, Adapter: a}
}

// Service returns the underlying imagetransfer.Service.
func (a *Adapter[Row]) Service() *imagetransfer.Service { return a.svc }

func (a *Adapter[Row]) mapErr(err error) error {
	if errors.Is(err, imagetransfer.ErrSessionsStopped) {
		return hub.ErrSessionsStopped
	}
	if a.notFoundErr != nil && errors.Is(err, imagetransfer.ErrNotFound) {
		return a.notFoundErr
	}
	return err
}

func (a *Adapter[Row]) mapRowErr(row *imagetransfer.ImageNode, err error) (Row, error) {
	var zero Row
	if a.mapRow != nil {
		zero = a.mapRow(row)
	}
	return zero, a.mapErr(err)
}

func (a *Adapter[Row]) PullImage(ctx context.Context, imageID uint, targetNodeUUID string, fetch archive.FetchRequest) (Row, error) {
	return a.mapRowErr(a.svc.PullImage(ctx, imageID, targetNodeUUID, fetch))
}

func (a *Adapter[Row]) PullImageForRequest(ctx context.Context, imageID uint, targetNodeUUID string, fetch archive.FetchRequest) (Row, error) {
	return a.mapRowErr(a.svc.PullImageForRequest(ctx, imageID, targetNodeUUID, fetch))
}

func (a *Adapter[Row]) SyncImageFromRate(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (Row, error) {
	return a.mapRowErr(a.svc.SyncImageFromRate(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB))
}

func (a *Adapter[Row]) SyncImageDirectFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (Row, error) {
	return a.mapRowErr(a.svc.SyncImageDirectFrom(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB))
}

func (a *Adapter[Row]) SyncImageFromRateForRequest(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (Row, error) {
	return a.mapRowErr(a.svc.SyncImageFromRateForRequest(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB))
}

func (a *Adapter[Row]) RetryImageSyncForRequest(ctx context.Context, imageID uint, targetNodeUUID string) (Row, error) {
	return a.mapRowErr(a.svc.RetryImageSyncForRequest(ctx, imageID, targetNodeUUID))
}

func (a *Adapter[Row]) CancelImageTransfer(ctx context.Context, imageID uint, targetNodeUUID string) (Row, error) {
	return a.mapRowErr(a.svc.CancelImageTransfer(ctx, imageID, targetNodeUUID))
}

func (a *Adapter[Row]) RemoveImageFromNode(ctx context.Context, imageID uint, targetNodeUUID string) (Row, error) {
	return a.mapRowErr(a.svc.RemoveImageFromNode(ctx, imageID, targetNodeUUID))
}

func (a *Adapter[Row]) ProbeImagePath(ctx context.Context, imageID uint, targetUUID, sourceUUID string) error {
	return a.mapErr(a.svc.ProbeImagePath(ctx, imageID, targetUUID, sourceUUID))
}

func (a *Adapter[Row]) ProbeImagePathResult(ctx context.Context, imageID uint, targetUUID, sourceUUID string) (proto.ImageSyncCopyResult, error) {
	res, err := a.svc.ProbeImagePathResult(ctx, imageID, targetUUID, sourceUUID)
	return res, a.mapErr(err)
}

func (a *Adapter[Row]) InspectImage(ctx context.Context, imageID uint, targetNodeUUID string) (proto.ImageInspectResult, error) {
	res, err := a.svc.InspectImage(ctx, imageID, targetNodeUUID)
	return res, a.mapErr(err)
}

func (a *Adapter[Row]) ImageExists(ctx context.Context, ref, nodeUUID string) (bool, error) {
	ok, err := a.svc.ImageExists(ctx, ref, nodeUUID)
	return ok, a.mapErr(err)
}

func (a *Adapter[Row]) WatchImageTransfer(imageID, nodeID uint) {
	a.svc.WatchImageTransfer(imageID, nodeID)
}

func (a *Adapter[Row]) CopyModelPath(ctx context.Context, req proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
	res, err := a.svc.CopyModelPath(ctx, req)
	return res, a.mapErr(err)
}

func (a *Adapter[Row]) ProbeModelPath(ctx context.Context, req proto.ModelSyncCopyRequest) error {
	return a.mapErr(a.svc.ProbeModelPath(ctx, req))
}

func (a *Adapter[Row]) StopModelSync(ctx context.Context, nodeUUID, key, transferID string) error {
	return a.mapErr(a.svc.StopModelSync(ctx, nodeUUID, key, transferID))
}

type storeAdapter struct {
	imagetransfer.Repo
	networks    NetworkPlanner
	planner     PullPlanner
	notFoundErr error
}

var _ imagetransfer.Store = storeAdapter{}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Ptr && rv.IsNil()
}

func (s storeAdapter) PullCandidates(imageRef string, nodeID uint, copies []string) ([]proto.ImagePullCandidate, error) {
	if isNilInterface(s.planner) {
		return nil, nil
	}
	candidates, err := s.planner.PullCandidatesForNode(nodeID, imageRef, copies)
	if s.notFoundErr != nil && errors.Is(err, s.notFoundErr) {
		return nil, imagetransfer.ErrNotFound
	}
	return candidates, err
}

func (s storeAdapter) StoragePath(source, target imagetransfer.Node) (netplan.StoragePath, error) {
	if isNilInterface(s.networks) {
		return netplan.StoragePath{}, messages.NoStoragePath(source.DisplayName, target.DisplayName)
	}
	path, err := s.networks.StoragePath(source.ID, target.ID)
	if errors.Is(err, netplan.ErrNoStoragePath) {
		return path, messages.NoStoragePath(source.DisplayName, target.DisplayName)
	}
	return path, err
}

func (s storeAdapter) PeerRelayAllowed(sourceID, targetID uint) bool {
	if isNilInterface(s.networks) {
		return false
	}
	return s.networks.PeerRelayAllowedByID(sourceID, targetID)
}

func (s storeAdapter) ControlPlaneNetwork() (proto.NetworkConfig, error) {
	if isNilInterface(s.planner) {
		return proto.NetworkConfig{}, nil
	}
	return s.planner.ControlPlaneNetwork()
}
