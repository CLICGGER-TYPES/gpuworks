package marketplace

import (
	"context"
	"encoding/json"
	"io/fs"
	"reflect"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Verified is local evidence for a subsequent preview. No catalog spec,
// deployment, package or user-visible copy is created by verification.
type Verified struct {
	YAML                                                       string
	Manifest                                                   officialspec.Manifest
	Envelope                                                   []byte
	OfficialProof                                              *officialspec.Proof
	KeyID, ReceivedFileSHA, ManifestSHA, PackageDigest, Format string
	Catalog                                                    ic.FlatCatalog
	Risks                                                      []officialspec.Exposure
	Weights                                                    string
	Verification                                               Verification
}

func validIdentity(hub string, m officialspec.Manifest) bool {
	if m.HubID != hub || !idPattern.MatchString(m.PublisherID) || !idPattern.MatchString(m.PlanID) || !idPattern.MatchString(m.ReleaseID) ||
		!idPattern.MatchString(m.Version) || ic.ValidateModelID(m.ModelKey) != nil || strings.TrimSpace(m.SpecName) == "" || !validDigest(m.ConfigSHA) {
		return false
	}
	officialPlan := "pln-" + digest([]byte("official:" + m.ModelKey + ":" + m.SpecName))[7:23]
	switch m.Source {
	case "official":
		return m.PublisherID == "pub-official" && m.PlanID == officialPlan
	case "community":
		return m.PublisherID != "pub-official" && m.PlanID != officialPlan
	default:
		return false
	}
}

func validateManifest(hub string, m officialspec.Manifest, format string) error {
	if !validIdentity(hub, m) || m.Capabilities == nil || len(m.Capabilities) != 0 || m.Risks == nil ||
		len(m.Files) == 0 || len(m.Files) > maxFiles {
		return ErrInvalid
	}
	prev := ""
	for _, r := range m.Risks {
		if r.ID <= prev || r.Code == "" || r.Field == "" || (r.Level != "high" && r.Level != "notice") {
			return ErrInvalid
		}
		prev = r.ID
	}
	prefix := "models/" + m.ModelKey + "/"
	model, root := false, false
	remaining := int64(maxExpanded)
	prev = ""
	for _, f := range m.Files {
		if f.Path <= prev || !fs.ValidPath(f.Path) || strings.ContainsAny(f.Path, "\\:\x00") || f.Size < 0 || f.Size > remaining || !hexDigest.MatchString(f.SHA256) {
			return ErrInvalid
		}
		prev = f.Path
		remaining -= f.Size
		switch {
		case format == "yaml" && f.Path == "model.yaml" && len(m.Files) == 1:
			return nil
		case format != "tar.gz":
			return ErrInvalid
		case f.Path == "manifest.yaml":
			root = true
		case f.Path == prefix+"model.yaml":
			model = true
		case !strings.HasPrefix(f.Path, prefix+"assets/"):
			return ErrInvalid
		}
	}
	if !model || !root || len(m.Files) < 3 {
		return ErrInvalid
	}
	return nil
}

func (x snapshot) verifyArtifact(now time.Time, a artifact, data []byte) (Verified, error) {
	var zero Verified
	if err := x.trusted(now); err != nil {
		return zero, err
	}
	env, body, err := open(a.env, releasePurpose, x.keys.active(releasePurpose, now))
	if err != nil {
		return zero, err
	}
	var m officialspec.Manifest
	if strictJSON(body, &m) != nil || validateManifest(x.hub.ID, m, a.format) != nil {
		return zero, ErrInvalid
	}
	sha := digest(body)
	if _, ok := x.revoked[m.ReleaseID]; ok {
		return zero, ErrRevoked
	}
	if err := verifyOfficial(env.Official, m, sha, x.hub.Official); err != nil {
		return zero, err
	}
	if len(a.files) != len(m.Files) {
		return zero, ErrMismatch
	}
	for _, f := range m.Files {
		entry := a.files[f.Path]
		if entry == nil {
			return zero, ErrMismatch
		}
		raw := entry.Data
		if f.Path == a.model {
			raw = a.body
		}
		if int64(len(raw)) != f.Size || digest(raw)[7:] != f.SHA256 {
			return zero, ErrMismatch
		}
	}
	// Only fully authenticated bytes reach the strict native validators.
	var doc ic.FlatCatalog
	var pkgDigest string
	if a.format == "yaml" {
		doc, err = ic.ParseYAML(data)
		if err != nil || len(doc.Models) != 1 || len(doc.Models[0].Specs) != 1 || len(doc.Models[0].Specs[0].Assets) != 0 {
			return zero, ErrArtifact
		}
	} else {
		pkg, err := ic.LoadPackage(a.files)
		if err != nil {
			return zero, ErrArtifact
		}
		doc = pkg.Catalog
		pkgDigest, err = ic.PackageDigest(a.files)
		if err != nil {
			return zero, ErrArtifact
		}
	}
	derived, risks, weights, err := officialspec.Reconstruct(doc, a.files, m)
	if err != nil || !reflect.DeepEqual(derived, m) {
		return zero, ErrMismatch
	}
	return Verified{YAML: string(a.body), Manifest: m, Envelope: a.env, OfficialProof: env.Official, ReceivedFileSHA: digest(data), ManifestSHA: sha,
		KeyID: env.KeyID, PackageDigest: pkgDigest, Format: a.format, Catalog: doc, Risks: risks, Weights: weights}, nil
}

// VerifyOffline never makes a request. If no Hub was selected, the untrusted
// hub_id is used only as an exact lookup into the local set of presets.
func (s *Service) VerifyOffline(ctx context.Context, hub string, data []byte) (Verified, error) {
	x, v, err := s.inspectOffline(ctx, hub, data)
	if err != nil {
		return Verified{}, err
	}
	return s.remember(ctx, x, v)
}

// inspectOffline performs the same strict validation without pinning a new
// release. A cancelled preview must leave the catalog unchanged.
func (s *Service) inspectOffline(ctx context.Context, hub string, data []byte) (snapshot, Verified, error) {
	a, err := splitArtifact(data)
	if err != nil {
		return snapshot{}, Verified{}, err
	}
	if hub == "" {
		hub, _, err = a.locator()
		if err != nil {
			return snapshot{}, Verified{}, err
		}
	}
	return s.inspectArtifact(ctx, hub, a, data)
}

// Unverified fields only locate a preset and a scoped retry. They never
// select a network endpoint, authorize a write or supply stored metadata.
func (a artifact) locator() (string, string, error) {
	var env envelope
	if strictJSON(a.env, &env) != nil {
		return "", "", ErrInvalid
	}
	body, err := decode64(env.Payload)
	var target struct {
		Hub  string `json:"hub_id"`
		Plan string `json:"plan_id"`
	}
	if err != nil || json.Unmarshal(body, &target) != nil || !idPattern.MatchString(target.Hub) || !idPattern.MatchString(target.Plan) {
		return "", "", ErrInvalid
	}
	return target.Hub, target.Plan, nil
}

func (s *Service) inspectArtifact(ctx context.Context, hub string, a artifact, data []byte) (snapshot, Verified, error) {
	x, err := s.snapshot(ctx, hub)
	if err != nil {
		return snapshot{}, Verified{}, err
	}
	v, err := x.verifyArtifact(s.now(), a, data)
	return x, v, err
}

func (s *Service) remember(ctx context.Context, x snapshot, v Verified) (Verified, error) {
	// Parsing a large package can cross the signer's validity boundary.
	now := s.now()
	if err := x.trusted(now); err != nil {
		return Verified{}, err
	}
	if x.keys.active(releasePurpose, now)[v.KeyID] == nil {
		return Verified{}, ErrUntrusted
	}
	v.Verification = x.status(now)
	pin := marketstate.Binding{HubID: x.hub.ID, ReleaseID: v.Manifest.ReleaseID, ManifestSHA: v.ManifestSHA}
	if err := s.db.AcceptCommunityMaterial(ctx, x.hub.ID, x.rows, nil, []marketstate.Binding{pin}); err != nil {
		return Verified{}, err
	}
	return v, nil
}
