package marketplace

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

type PreviewStore interface {
	CatalogStore
	CommunityCopies(context.Context) ([]marketstate.CommunityCurrent, error)
	CommunityComparison(context.Context, string, string, string, string) (*marketstate.CommunityComparison, error)
}

type Inventory interface {
	CatalogGPUs(context.Context) ([]chipmatch.GPU, error)
	CheckResources(context.Context, func(chipmatch.GPU) bool, *ic.InferenceSpec, string, string) (dto.CommunityChecks, error)
	Blockers(context.Context, ic.InferenceModel, func(chipmatch.GPU) bool, bool) ([]string, error)
}

// Previews owns the short-lived ticket key. Restarting invalidates pending
// reviews. Neither the uploaded archive nor the authorization is persisted.
type Previews struct {
	catalog       *Service
	marketOrigin  string // local comparison only, never an outbound request target
	db            PreviewStore
	inventory     Inventory
	imports       ImportStore
	refresh       catalogRefresh
	confirmations sync.Map // hub/plan -> completion channel, only while in flight
	receipts      bool     // cluster opt-in, never controlled by an import request
	key           [32]byte
}

func NewPreviews(catalog *Service, db PreviewStore, inventory Inventory) *Previews {
	p := &Previews{catalog: catalog, db: db, inventory: inventory}
	_, _ = rand.Read(p.key[:])
	return p
}

type Viewer struct {
	Account   uint
	Tenant    uint
	CanDeploy bool
}

type Difference struct{ Field, From, To string }

type Preview struct {
	YAML                                         string
	Manifest                                     officialspec.Manifest
	ManifestSHA, FileSHA, Format, Image, Weights string
	Risks                                        []officialspec.Exposure
	Verification                                 Verification
	Token                                        string
	ExpiresAt                                    time.Time
	ExpectedRelease                              *string
	Revision                                     int64
	Diff                                         []Difference
	Blockers                                     []string
}

// Plans only browses the local signed index. A user-supplied string never
// becomes a remote endpoint, and offline installations deny browsing.
func (p *Previews) Plans(ctx context.Context, hub, query string) (string, Catalog, error) {
	hub, err := p.resolveHub(hub)
	if err != nil {
		return "", Catalog{}, err
	}
	if err = p.syncIfDue(ctx, hub); err != nil {
		return "", Catalog{}, err
	}
	result, err := p.catalog.Browse(ctx, hub, query, nil)
	return hub, result, err
}

func (p *Previews) Offline(ctx context.Context, viewer Viewer, raw []byte) (Preview, error) {
	if viewer.Account == 0 || viewer.Tenant == 0 {
		return Preview{}, ErrInvalid
	}
	x, v, err := p.catalog.inspectOffline(ctx, "", raw)
	if err != nil {
		return Preview{}, err
	}
	m := v.Manifest
	current, err := p.db.CommunityComparison(ctx, m.HubID, m.PlanID, m.ReleaseID, v.ManifestSHA)
	if err != nil {
		return Preview{}, err
	}
	model := v.Catalog.Models[0]
	spec := model.Specs[0]
	result := Preview{YAML: v.YAML, Manifest: m, ManifestSHA: v.ManifestSHA, FileSHA: v.ReceivedFileSHA, Format: v.Format,
		Image: spec.Image, Weights: v.Weights, Risks: v.Risks, Diff: []Difference{}}
	if current != nil {
		if current.PublisherID != m.PublisherID || current.ModelKey != m.ModelKey ||
			(current.PublisherKind == "official") != (m.Source == "official") ||
			(current.ReleaseID == m.ReleaseID && current.ManifestSHA != v.ManifestSHA) {
			return Preview{}, marketstate.ErrConflict
		}
		result.ExpectedRelease = &current.ReleaseID
		result.Revision = current.Revision
		if current.ReleaseID != m.ReleaseID {
			result.Diff, err = changes(current, v)
			if err != nil {
				return Preview{}, err
			}
		}
	}
	result.Blockers, err = p.blockers(ctx, model, viewer.CanDeploy)
	if err != nil {
		return Preview{}, err
	}
	// A concurrent rotation or revocation must not leave a new ticket
	// authorized by an obsolete snapshot. Confirmation rechecks these as well.
	rows, err := p.db.CommunityStreams(ctx, m.HubID)
	if err != nil {
		return Preview{}, err
	}
	if !slices.EqualFunc(x.rows, rows, func(a, b marketstate.Stream) bool {
		return a.Stream == b.Stream && a.Revision == b.Revision && a.Digest == b.Digest
	}) {
		return Preview{}, marketstate.ErrConflict
	}
	now := p.catalog.now()
	if err = x.trusted(now); err != nil {
		return Preview{}, err
	}
	if x.keys.active(releasePurpose, now)[v.KeyID] == nil {
		return Preview{}, ErrUntrusted
	}
	result.Verification = x.status(now)
	result.ExpiresAt = now.Truncate(time.Second).Add(5 * time.Minute)
	result.Token = p.issue(bindOffline(viewer, v, current, result.Verification), result.ExpiresAt)
	return result, nil
}

func (p *Previews) blockers(ctx context.Context, model ic.InferenceModel, canDeploy bool) ([]string, error) {
	spec := model.Specs[0]
	rule := Plan{SpecName: spec.Name, GPUs: predicate(spec.GPUs), Quantization: spec.Weights.Quantization, Unsupported: model.Unsupported}
	return p.inventory.Blockers(ctx, model, rule.matches, canDeploy)
}

func changes(old *marketstate.CommunityComparison, v Verified) ([]Difference, error) {
	models, err := ic.ToFlatStoreModels(v.Catalog)
	if err != nil {
		return nil, ErrArtifact
	}
	next := models[0].Specs[0]
	diff := []Difference{}
	add := func(name, from, to string) {
		if from != to {
			diff = append(diff, Difference{name, from, to})
		}
	}
	add("version", old.Version, v.Manifest.Version)
	add("spec_name", old.OriginalSpecName, v.Manifest.SpecName)
	add("engine", old.Engine, next.Engine)
	add("image", old.Image, next.Image)
	add("image_sources", old.ImageSources, next.ImageSources)
	add("quantization", old.Quantization, next.Quantization)
	add("weights", old.WeightSources, next.WeightSources)
	add("gpus", old.GPUs, next.GPUs)
	add("placement", old.Placement, next.Placement)
	add("context_length", contextLimit(old.Args), contextLimit(next.Args))
	add("args", old.Args, next.Args)
	add("env", old.Env, next.Env)
	add("entrypoint", old.Entrypoint, next.Entrypoint)
	add("pre_start_argv", old.PreStartArgv, next.PreStartArgv)
	add("pre_start_script", old.PreStartScript, next.PreStartScript)
	add("docker_args", old.DockerArgs, next.DockerArgs)
	add("manual_command", old.ManualCommand, next.ManualCommand)
	add("assets", old.Assets, next.Assets)
	return diff, nil
}

// A model's shared context length may belong to a different publisher.
// Only compare limits actually declared by the two specs.
func contextLimit(raw string) string {
	var args []string
	if json.Unmarshal([]byte(raw), &args) != nil {
		return ""
	}
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--max-model-len", "--context-length":
			if inline {
				return value
			}
			if i+1 < len(args) {
				return args[i+1]
			}
		}
	}
	return ""
}

// Bind the independently projected risk list as well as the signed
// manifest and exact file. A changed local rule requires a fresh review.
type ticketBinding struct {
	Account                                                           uint
	Tenant                                                            uint
	Mode, Hub, Plan, Release, Publisher, Source, FileSHA, ManifestSHA string
	Resolution, DetailSHA                                             string
	StreamDigests                                                     [3]string
	Copy, Previous, Risks, Comparison                                 string
	Revision, Keys, Revocations, Index                                int64
}

func bindOffline(viewer Viewer, v Verified, old *marketstate.CommunityComparison, status Verification) ticketBinding {
	m := v.Manifest
	b := ticketBinding{Account: viewer.Account, Tenant: viewer.Tenant, Mode: "offline", Hub: m.HubID, Plan: m.PlanID, Release: m.ReleaseID,
		Publisher: m.PublisherID, Source: m.Source, FileSHA: v.ReceivedFileSHA, ManifestSHA: v.ManifestSHA, Keys: status.KeysRevision, Revocations: status.RevocationsRevision}
	risks, _ := json.Marshal(v.Risks) // Exposure contains only strings.
	b.Risks = digest(risks)
	if old != nil {
		b.Copy, b.Previous, b.Revision = old.CopyID, old.ReleaseID, old.Revision
	}
	return b
}

const ticketHeader = 8 + 16 // expiry plus a fresh random ID per preview

func (p *Previews) ticketMAC(header []byte, b ticketBinding) []byte {
	mac := hmac.New(sha256.New, p.key[:])
	mac.Write(header)
	_ = json.NewEncoder(mac).Encode(b)
	return mac.Sum(nil)
}

func (p *Previews) issue(b ticketBinding, expires time.Time) string {
	header := make([]byte, ticketHeader)
	binary.BigEndian.PutUint64(header, uint64(expires.Unix()))
	_, _ = rand.Read(header[8:])
	return b64.EncodeToString(append(header, p.ticketMAC(header, b)...))
}

// The consuming transaction also enforces single use and the deadline.
func (p *Previews) ticketDeadline(token string, b ticketBinding) (time.Time, error) {
	raw, err := decode64(token)
	if err != nil || len(raw) != ticketHeader+sha256.Size || !hmac.Equal(raw[ticketHeader:], p.ticketMAC(raw[:ticketHeader], b)) {
		return time.Time{}, marketstate.ErrPreview
	}
	expiry := time.Unix(int64(binary.BigEndian.Uint64(raw)), 0).UTC()
	if !p.catalog.now().Before(expiry) {
		return time.Time{}, marketstate.ErrPreview
	}
	return expiry, nil
}
