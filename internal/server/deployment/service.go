package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// ReviewRequest pairs the authenticated principal with the snapshot
// resolved in that principal's catalog scope.
type ReviewRequest struct {
	Caller   Caller
	Template *store.DeploymentTemplate
}

// Verifier authenticates a local release before the planner
// reads its executable fields. It never authorizes implicit selection.
type Verifier interface {
	VerifyDeployment(context.Context, ReviewRequest) (Review, error)
}

// Review checks the actual hardware and either issues a fresh
// ticket or verifies the one submitted with the create headers.
type Review interface {
	Authorization() marketstate.DeploymentAuthorization
	Matches(chipmatch.GPU) bool
	DeploymentCheck(context.Context, string, string, []officialspec.Exposure, *dto.CommunityConfirmation) (*dto.CommunityCheck, error)
}

// Deps is what the deployment use cases read and call. Every function may be
// nil: the use case then reads what the store recorded instead.
type Deps struct {
	Marketplace Verifier
	Store       *store.Store
	Log         *slog.Logger
	// Online reports whether a node's agent is connected.
	Online func(uuid string) bool
	// UCXNetlinkHang is the live fact a node's agent last reported about its
	// kernel hanging UCX (NIXL): nil when it does not, was not reported, or
	// the node is offline. Nil means no node is known to.
	UCXNetlinkHang func(uuid string) *proto.UCXNetlinkHang
	// NodeSync pushes a node its desired state again.
	NodeSync interface{ SyncNode(uuid string) error }
	// CallNode is a short RPC to a node's agent.
	CallNode func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
	// ImageExists reports whether a node already holds an image.
	ImageExists     func(ctx context.Context, ref, nodeUUID string) (bool, error)
	CatalogPackages *packages.Store
	// FetchModelMeta reads a model's metadata from the first of candidates
	// that serves it (modelmeta.FetchFrom), the app's reader. Only when it is
	// set does a model diagnostic probe the source from the management node.
	FetchModelMeta func(ctx context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error)
	// ReadModelMeta is the reader Service.FetchModelMeta falls back on when
	// FetchModelMeta is nil (the server reading the source itself); nil reads
	// none.
	ReadModelMeta func(ctx context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error)
	// Networks resolves node networks; nil reads every declared network from
	// Store.
	Networks *network.Service
	// AfterAutomaticPick, when set, runs right after the server picked a node
	// for a create and before the create re-checks it: tests use it to take
	// the picked cards in that window, the race a fleet of concurrent creates
	// hits.
	AfterAutomaticPick func(nodeUUID string)
	// NodeCaps is what a connected node's agent advertised, nil for an
	// offline one (hub.Hub.NodeCaps). A preview reads it to build the command
	// the controller will send that node (planning.TranslatesServedName); nil
	// counts every agent as offline.
	NodeCaps func(nodeUUID string) []string
	// ResourceLimitsUnavailable is why a connected node's agent cannot
	// enforce container limits (hub.Hub.ResourceLimitsUnavailable); nil or
	// empty says nothing, and a limited launch on an agent without the
	// capability then reads as an older agent.
	ResourceLimitsUnavailable func(nodeUUID string) string
	// HostMemory is a node's host memory as its agent recently reported it
	// (planning.RecentHostMemory); nil knows nothing and refuses nothing.
	HostMemory planning.HostMemory
	// CountLimits judges the writes that ask for more against their
	// tenant's count limits; nil limits nothing.
	CountLimits CountLimits
}

// Service runs the deployment use cases over Deps. It keeps no state of its
// own, so building one per request costs nothing.
type Service struct {
	d Deps
	// Only on a request-local copy. Neither an account nor a verified row
	// can leak into another evaluation, including concurrent auto-placement.
	target       *store.DeploymentTemplate
	targetErr    error
	review       Review
	confirmation *confirmedLaunch
	// edited is the managed deployment an evaluation previews an edit of;
	// target is then the release it runs (forManagedEdit).
	edited *store.Deployment
}

// Caller is who asks for a use case that writes a deployment: the tenant
// it is made in and the account it is owned by (ADR 0099 decision 3). The
// API takes both from the request; a deployment is never made for no
// account.
type Caller struct {
	Tenant  store.TenantID
	Account uint
}

// errNoCaller refuses a write for a caller that names no account or tenant.
// The API's authentication names both on every request that reaches a
// deployment write, so it is the server's own failure, never the request's.
var errNoCaller = errors.New("a deployment is written for an account of a tenant; the caller names none")

func (c Caller) check() error {
	if c.Tenant == 0 || c.Account == 0 {
		return internal(errNoCaller)
	}
	return nil
}

// New is the deployment use cases over d.
func New(d Deps) *Service { return &Service{d: d} }

// networks is the network service Deps names, or one over the store.
func (s *Service) networks() *network.Service {
	if s.d.Networks == nil {
		return network.New(s.d.Store, network.StoreCatalog{Store: s.d.Store})
	}
	return s.d.Networks
}
