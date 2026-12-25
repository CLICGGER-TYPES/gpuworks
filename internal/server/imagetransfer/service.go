// Package imagetransfer orchestrates image pulls, direct peer syncs, archive
// relays, stall watchdogs, and peer model transfer coordination over a narrow
// transport seam, keeping the agent hub focused on sessions, lanes, RPC, and
// desired-state push.
package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagetransfer/transfermodel"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
)

const (
	ImageStateAbsent  = transfermodel.ImageStateAbsent
	ImageStatePulling = transfermodel.ImageStatePulling
	ImageStatePresent = transfermodel.ImageStatePresent
	ImageStateSyncing = transfermodel.ImageStateSyncing
	ImageStateFailed  = transfermodel.ImageStateFailed
)

// ErrNotFound is returned by Store readers when an image, node, or image-node
// ledger row does not exist.
var ErrNotFound = transfermodel.ErrNotFound

// ErrSessionsStopped is returned when the underlying transport has stopped
// admitting session-scoped transfer work.
var ErrSessionsStopped = errors.New("agent sessions are stopped")

// Image is the catalog image projection needed by transfer orchestration.
type Image = transfermodel.Image

// Node is the node projection needed by transfer orchestration.
type Node = transfermodel.Node

// ImageNode is the per-node image ledger row projection manipulated by
// transfer orchestration.
type ImageNode = transfermodel.ImageNode

// ArchiveRelay sends a peer archive RPC over a server-relayed data-lane bridge.
type ArchiveRelay func(ctx context.Context, method, transferID string, params any) (json.RawMessage, error)

// Transport is the narrow session/RPC/stream surface Service needs from the
// agent hub.
type Transport interface {
	Online(uuid string) bool
	HasCap(uuid, cap string) bool
	CallNode(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
	CallNodeForTransfer(ctx context.Context, uuid, method string, params any, long bool) (json.RawMessage, error)
	CallNodeLongWithTail(ctx context.Context, uuid, method string, params any, tail time.Duration, onLateRefusal func(error)) (json.RawMessage, error)
	OpenStream(ctx context.Context, nodeUUID string, hdr proto.StreamHeader) (net.Conn, error)
	AwaitReconnecting(ctx context.Context, nodeUUID string) error
	BeginSessionWork() (epoch context.Context, done func(), ok bool)
	TrackSessionWork(fn func())
	BeginObservedPeerTransfer(ctx context.Context, spec prepobs.PeerTransferSpec) (context.Context, func(error, bool))
	ArchiveRelayFor(sourceUUID, targetUUID, kind, transferID string, onBusy func()) ArchiveRelay
	CancelPeerTransfer(transferID string)
	NodeNotConnectedErr(uuid string) error
}

// Repo is the pure-persistence half of Store (image/node ledger CRUD and
// model-sync status writes), decoupled from network/pull planning.
type Repo interface {
	GetImage(id uint) (Image, error)
	NodeByUUID(uuid string) (Node, error)
	NodeByID(id uint) (Node, error)
	ImageNode(imageID, nodeID uint) (*ImageNode, error)
	ImageNodesForImage(imageID uint) ([]ImageNode, error)
	SyncingImageNodes() ([]ImageNode, error)
	DirectImageTransfersForNode(nodeID uint) ([]ImageNode, error)
	TryStartImageTransfer(ctx context.Context, expected, next *ImageNode) (*ImageNode, bool, error)
	FinishImagePullIfUnchanged(ctx context.Context, expected *ImageNode, message string) error
	FailImageTransferIfActive(imageID, nodeID uint, transferID, message string) error
	FailImageSyncIfActiveCode(imageID, nodeID uint, transferID, message, code string) error
	FailImageNodeIfUnchanged(imageID, nodeID uint, transferID string, updatedAt time.Time, message string) (bool, error)
	CancelImageNodeTransferIfActive(imageID, nodeID uint, transferID, message, code string) (bool, error)
	MarkImageSyncWaiting(imageID, nodeID uint, transferID, message, code string) (bool, error)
	RestartImageSyncIfActive(imageID, nodeID uint, oldTransferID, newTransferID string, sourceNodeID uint, sizeBytes, rateLimitKiB int64) (bool, error)
	KeepImageSourceAccount(imageID, nodeID uint, transferID, message, code string) error
	RecordImageTransferBytes(imageID, nodeID uint, transferID string, bytes int64) (bool, error)
	UpdateImageSyncProgressIfActive(imageID, nodeID uint, transferID string, sizeBytes, transferredBytes, rateBPS int64) (bool, error)
	ApplyImageNodeStatus(imageID, nodeID uint, status proto.ImageNodeStatus) error
	UpsertImageNode(row *ImageNode) (*ImageNode, error)
	MarkImageNodeAbsent(imageID, nodeID uint, message string) error
	MarkModelSyncWaiting(key, transferID, message, code string) error
	KeepModelSourceAccount(key, transferID, message, code string) error
}

// Store is the narrow persistence and planning surface Service needs without
// importing internal/server/store directly.
type Store interface {
	Repo
	PullCandidates(imageRef string, nodeID uint, copies []string) ([]proto.ImagePullCandidate, error)
	StoragePath(source, target Node) (netplan.StoragePath, error)
	PeerRelayAllowed(sourceID, targetID uint) bool
	ControlPlaneNetwork() (proto.NetworkConfig, error)
}

// Config overrides timing or clock defaults; zero fields use production values.
type Config struct {
	Now                    func() time.Time
	StallCheck             time.Duration
	StallAfter             time.Duration
	TakeoverGrace          time.Duration
	ConfirmWait            time.Duration
	ModelSourceAccountTail time.Duration
}

// Service owns image and peer model transfer orchestration over Transport.
type Service struct {
	store     Store
	transport Transport
	log       *slog.Logger

	cfgMu                  sync.RWMutex
	nowFn                  func() time.Time
	stallCheck             time.Duration
	stallAfter             time.Duration
	takeoverGrace          time.Duration
	confirmWait            time.Duration
	modelSourceAccountTail time.Duration

	outboundAllowPrivateHosts []string
	readPrivateHosts          func() []string

	syncMu     sync.Mutex
	syncOwners map[string]context.CancelFunc

	watchMu sync.Mutex
	watches map[[2]uint]map[string]struct{}
}

// New builds an image and model transfer orchestrator.
func New(st Store, tr Transport, log *slog.Logger, cfg ...Config) *Service {
	if log == nil {
		log = slog.Default()
	}
	var c Config
	if len(cfg) > 0 {
		c = cfg[0]
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.StallCheck <= 0 {
		c.StallCheck = 30 * time.Second
	}
	if c.StallAfter <= 0 {
		c.StallAfter = 15 * time.Minute
	}
	if c.TakeoverGrace <= 0 {
		c.TakeoverGrace = time.Minute
	}
	if c.ConfirmWait <= 0 {
		c.ConfirmWait = 2 * time.Minute
	}
	if c.ModelSourceAccountTail <= 0 {
		c.ModelSourceAccountTail = 5 * time.Second
	}
	return &Service{
		store:                  st,
		transport:              tr,
		log:                    log,
		nowFn:                  c.Now,
		stallCheck:             c.StallCheck,
		stallAfter:             c.StallAfter,
		takeoverGrace:          c.TakeoverGrace,
		confirmWait:            c.ConfirmWait,
		modelSourceAccountTail: c.ModelSourceAccountTail,
		syncOwners:             make(map[string]context.CancelFunc),
		watches:                make(map[[2]uint]map[string]struct{}),
	}
}

// SetOutboundAllowPrivateHosts sets static administrator exceptions for archive
// HTTP requests.
func (s *Service) SetOutboundAllowPrivateHosts(hosts []string) {
	s.cfgMu.Lock()
	s.outboundAllowPrivateHosts = append([]string(nil), hosts...)
	s.readPrivateHosts = nil
	s.cfgMu.Unlock()
}

// SetOutboundPrivateHostsReader installs the shared, concurrency-safe machine
// policy for outbound archive HTTP requests.
func (s *Service) SetOutboundPrivateHostsReader(read func() []string) {
	s.cfgMu.Lock()
	s.readPrivateHosts = read
	s.cfgMu.Unlock()
}

func (s *Service) outboundPrivateHosts() []string {
	s.cfgMu.RLock()
	read := s.readPrivateHosts
	hosts := s.outboundAllowPrivateHosts
	s.cfgMu.RUnlock()
	if read != nil {
		return read()
	}
	return hosts
}

func (s *Service) outboundTransport() *outbound.SafeTransport {
	return outbound.TransportWithPrivateHosts(s.store.ControlPlaneNetwork, s.outboundPrivateHosts)
}

func (s *Service) now() time.Time {
	s.cfgMu.RLock()
	fn := s.nowFn
	s.cfgMu.RUnlock()
	return fn()
}

func (s *Service) stallTimings() (check, after time.Duration) {
	s.cfgMu.RLock()
	check, after = s.stallCheck, s.stallAfter
	s.cfgMu.RUnlock()
	return check, after
}

func (s *Service) getTakeoverGrace() time.Duration {
	s.cfgMu.RLock()
	d := s.takeoverGrace
	s.cfgMu.RUnlock()
	return d
}

func (s *Service) getConfirmWait() time.Duration {
	s.cfgMu.RLock()
	d := s.confirmWait
	s.cfgMu.RUnlock()
	return d
}

func (s *Service) getModelSourceAccountTail() time.Duration {
	s.cfgMu.RLock()
	d := s.modelSourceAccountTail
	s.cfgMu.RUnlock()
	return d
}

// SetClock overrides the service clock (for deterministic tests).
func (s *Service) SetClock(now func() time.Time) {
	s.cfgMu.Lock()
	if now == nil {
		now = time.Now
	}
	s.nowFn = now
	s.cfgMu.Unlock()
}

// SetStallTimings overrides the stall watchdog intervals (for tests).
func (s *Service) SetStallTimings(check, after time.Duration) {
	s.cfgMu.Lock()
	if check > 0 {
		s.stallCheck = check
	}
	if after > 0 {
		s.stallAfter = after
	}
	s.cfgMu.Unlock()
}

// SetTakeoverGrace overrides the orphan takeover grace period (for tests).
func (s *Service) SetTakeoverGrace(d time.Duration) {
	s.cfgMu.Lock()
	if d > 0 {
		s.takeoverGrace = d
	}
	s.cfgMu.Unlock()
}

// SetConfirmWait overrides the post-transfer load confirmation wait (for tests).
func (s *Service) SetConfirmWait(d time.Duration) {
	s.cfgMu.Lock()
	if d > 0 {
		s.confirmWait = d
	}
	s.cfgMu.Unlock()
}

// SetModelSourceAccountTail overrides the late source refusal wait (for tests).
func (s *Service) SetModelSourceAccountTail(d time.Duration) {
	s.cfgMu.Lock()
	if d > 0 {
		s.modelSourceAccountTail = d
	}
	s.cfgMu.Unlock()
}

// OwnsImageSync reports whether this service currently drives transferID.
func (s *Service) OwnsImageSync(transferID string) bool {
	return s.ownsImageSync(transferID)
}

// ActiveOwnerCount returns the number of active transfer drivers owned by s.
func (s *Service) ActiveOwnerCount() int {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return len(s.syncOwners)
}

// ActiveWatchCount returns the number of image/node keys with active stall watchers.
func (s *Service) ActiveWatchCount() int {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	return len(s.watches)
}
